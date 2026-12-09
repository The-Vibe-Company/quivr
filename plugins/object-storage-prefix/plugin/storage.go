package plugin

import (
	"container/heap"
	"context"
	"errors"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

var (
	errObjectMissing  = errors.New("object missing")
	errObjectChanged  = errors.New("object changed")
	errObjectTooLarge = errors.New("object too large")
)

type objectMeta struct {
	Key          string
	ETag         string
	Size         int64
	LastModified time.Time
}

type storage struct {
	transport *http.Transport
	client    *s3.Client
	cfg       prefixConfig
}

type storageSecret struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token"`
}

func decodeStorageSecret(credential quivrplugin.Credential) (storageSecret, error) {
	var secret storageSecret
	if credential.Decode(&secret) != nil || secret.AccessKeyID == "" || secret.SecretAccessKey == "" {
		return secret, quivrplugin.AccessError("missing_credential", "deposit object-storage credentials")
	}
	return secret, nil
}

func newStorage(c prefixConfig, credential quivrplugin.Credential) (*storage, error) {
	secret, err := decodeStorageSecret(credential)
	if err != nil {
		return nil, err
	}
	tr, client := newStorageClients(c, secret)
	return &storage{client: client, cfg: c, transport: tr}, nil
}

func newStorageClients(c prefixConfig, secret storageSecret) (*http.Transport, *s3.Client) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.MaxIdleConnsPerHost = 32
	client := s3.NewFromConfig(aws.Config{
		Region:      c.Region,
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(secret.AccessKeyID, secret.SecretAccessKey, secret.SessionToken)),
		HTTPClient: &http.Client{
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, func(o *s3.Options) {
		if c.Endpoint != "" {
			o.BaseEndpoint = aws.String(c.Endpoint)
			o.UsePathStyle = true
		}
	})
	return tr, client
}

// Never expose SDK errors: they may include endpoints, signed requests or keys.
func storageError(err error) error {
	if err == nil {
		return nil
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "ExpiredToken", "InvalidToken":
			return quivrplugin.AccessError("storage_access_denied", "object storage refused the credential")
		case "PreconditionFailed":
			return quivrplugin.TransientError("object_changed", "the object changed after it was listed")
		case "NoSuchKey", "NotFound", "NoSuchBucket":
			return quivrplugin.SourceError("object_missing", "the object or bucket is unavailable")
		}
	}
	return quivrplugin.TransientError("storage_unavailable", "object storage did not complete the request")
}

// listAfterKey streams matching objects lexicographically after startAfter.
// It returns up to limit objects plus a boolean indicating whether more objects
// remain under the prefix after the returned slice.
func (s *storage) listAfterKey(ctx context.Context, startAfter string, limit int) ([]objectMeta, bool, error) {
	input := &s3.ListObjectsV2Input{
		Bucket:  aws.String(s.cfg.Bucket),
		Prefix:  aws.String(s.cfg.Prefix),
		MaxKeys: aws.Int32(1000),
	}
	if startAfter != "" {
		input.StartAfter = aws.String(startAfter)
	}
	pages := s3.NewListObjectsV2Paginator(s.client, input)
	out := make([]objectMeta, 0, min(limit, 128))
	for pages.HasMorePages() {
		p, err := pages.NextPage(ctx)
		if err != nil {
			return nil, false, storageError(err)
		}
		for _, entry := range p.Contents {
			key := aws.ToString(entry.Key)
			if startAfter != "" && key <= startAfter {
				continue
			}
			if !s.cfg.acceptsKey(key) {
				continue
			}
			etag := aws.ToString(entry.ETag)
			if len(key) > 512 || len(etag) > 256 || etag == "" {
				return nil, false, quivrplugin.SourceError("unsupported_object_identity", "object key or ETag exceeds the reference bound")
			}
			if len(out) == limit {
				return out, true, nil
			}
			out = append(out, objectMeta{
				Key:          key,
				ETag:         etag,
				Size:         aws.ToInt64(entry.Size),
				LastModified: aws.ToTime(entry.LastModified).UTC(),
			})
		}
	}
	return out, false, nil
}

func metaBefore(a, b objectMeta) bool {
	if !a.LastModified.Equal(b.LastModified) {
		return a.LastModified.Before(b.LastModified)
	}
	return a.Key < b.Key
}

// maxObjectHeap keeps the largest (latest) objectMeta at index 0 so a bounded
// heap of size limit retains the smallest (earliest) limit objects in O(limit) memory.
type maxObjectHeap []objectMeta

func (h maxObjectHeap) Len() int           { return len(h) }
func (h maxObjectHeap) Less(i, j int) bool { return metaBefore(h[j], h[i]) }
func (h maxObjectHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *maxObjectHeap) Push(x any)        { *h = append(*h, x.(objectMeta)) }
func (h *maxObjectHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// listAfterTimestamp scans the prefix and returns up to limit matching objects
// strictly after (afterTime, afterKey) sorted deterministically by
// (LastModified ASC, Key ASC), plus whether additional matching objects exist
// beyond limit. Memory is bounded by O(limit).
func (s *storage) listAfterTimestamp(ctx context.Context, afterTime time.Time, afterKey string, limit int) ([]objectMeta, bool, error) {
	if limit < 1 {
		limit = 1
	}
	input := &s3.ListObjectsV2Input{
		Bucket:  aws.String(s.cfg.Bucket),
		Prefix:  aws.String(s.cfg.Prefix),
		MaxKeys: aws.Int32(1000),
	}
	pages := s3.NewListObjectsV2Paginator(s.client, input)
	h := make(maxObjectHeap, 0, min(limit, 128))
	hasMore := false
	for pages.HasMorePages() {
		p, err := pages.NextPage(ctx)
		if err != nil {
			return nil, false, storageError(err)
		}
		for _, entry := range p.Contents {
			key := aws.ToString(entry.Key)
			if !s.cfg.acceptsKey(key) {
				continue
			}
			etag := aws.ToString(entry.ETag)
			if len(key) > 512 || len(etag) > 256 || etag == "" {
				return nil, false, quivrplugin.SourceError("unsupported_object_identity", "object key or ETag exceeds the reference bound")
			}
			mtime := aws.ToTime(entry.LastModified).UTC()
			if !afterTime.IsZero() {
				if mtime.Before(afterTime) || (mtime.Equal(afterTime) && key <= afterKey) {
					continue
				}
			}
			meta := objectMeta{
				Key:          key,
				ETag:         etag,
				Size:         aws.ToInt64(entry.Size),
				LastModified: mtime,
			}
			if len(h) < limit {
				heap.Push(&h, meta)
			} else {
				hasMore = true
				if metaBefore(meta, h[0]) {
					h[0] = meta
					heap.Fix(&h, 0)
				}
			}
		}
	}
	out := []objectMeta(h)
	sort.Slice(out, func(i, j int) bool {
		return metaBefore(out[i], out[j])
	})
	return out, hasMore, nil
}

func (s *storage) get(ctx context.Context, key, etag string, maxBytes int64) ([]byte, string, error) {
	data, contentType, _, err := s.read(ctx, key, etag, maxBytes)
	return data, contentType, err
}

// read is get that also returns the ETag; an empty etag reads the current
// object without a precondition.
func (s *storage) read(ctx context.Context, key, etag string, maxBytes int64) ([]byte, string, string, error) {
	in := &s3.GetObjectInput{
		Bucket: aws.String(s.cfg.Bucket),
		Key:    aws.String(key),
	}
	if etag != "" {
		in.IfMatch = aws.String(etag)
	}
	p, err := s.client.GetObject(ctx, in)
	if err != nil {
		var api smithy.APIError
		if errors.As(err, &api) {
			switch api.ErrorCode() {
			case "NoSuchKey", "NotFound":
				return nil, "", "", errObjectMissing
			case "PreconditionFailed":
				return nil, "", "", errObjectChanged
			}
		}
		return nil, "", "", storageError(err)
	}
	defer p.Body.Close()
	gotETag := aws.ToString(p.ETag)
	if etag != "" && gotETag != "" && gotETag != etag {
		return nil, "", "", errObjectChanged
	}
	if etag == "" && (gotETag == "" || len(gotETag) > 256) {
		return nil, "", "", quivrplugin.SourceError("unsupported_object_identity", "object storage returned no usable ETag")
	}
	if etag != "" {
		gotETag = etag
	}
	data, err := readBody(p.Body, maxBytes, aws.ToInt64(p.ContentLength))
	if err != nil {
		if errors.Is(err, errObjectTooLarge) {
			return nil, "", "", errObjectTooLarge
		}
		return nil, "", "", quivrplugin.TransientError("storage_unavailable", "object download did not complete")
	}
	return data, aws.ToString(p.ContentType), gotETag, nil
}

// readBody reads at most maxBytes plus one, using the response length to
// size small bodies in one allocation instead of growing a buffer.
func readBody(body io.Reader, maxBytes, length int64) ([]byte, error) {
	const preallocLimit = int64(1 << 20)
	if length > 0 && length <= maxBytes && length <= preallocLimit {
		data := make([]byte, int(length)+1)
		n, err := io.ReadFull(body, data)
		switch {
		case err == io.EOF || err == io.ErrUnexpectedEOF:
			return data[:n], nil
		case err != nil:
			return nil, err
		default:
			if length == maxBytes {
				return nil, errObjectTooLarge
			}
			rest, err := io.ReadAll(io.LimitReader(body, maxBytes+1-int64(n)))
			if err != nil {
				return nil, err
			}
			data = append(data[:n], rest...)
			if int64(len(data)) > maxBytes {
				return nil, errObjectTooLarge
			}
			return data, nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errObjectTooLarge
	}
	return data, nil
}

func (s *storage) close() { s.transport.CloseIdleConnections() }
