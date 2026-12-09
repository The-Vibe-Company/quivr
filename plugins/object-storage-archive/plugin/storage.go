package plugin

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

type object struct {
	Key  string
	ETag string
	Size int64
}
type storage struct {
	transport *http.Transport
	client    *s3.Client
	cfg       archiveConfig
	// pooled storage shares its transport with later requests; only owned
	// (unpooled) storage drops idle connections on close.
	pooled bool
}

type storageSecret struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token"`
}

func decodeStorageSecret(credential quivrplugin.Credential) (storageSecret, error) {
	var secret storageSecret
	if credential.Decode(&secret) != nil || secret.AccessKeyID == "" || secret.SecretAccessKey == "" {
		return storageSecret{}, quivrplugin.AccessError("missing_credential", "deposit object-storage credentials")
	}
	return secret, nil
}

func buildClient(c archiveConfig, secret storageSecret) (*s3.Client, *http.Transport) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.MaxIdleConnsPerHost = 32
	client := s3.NewFromConfig(aws.Config{Region: c.Region, Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(secret.AccessKeyID, secret.SecretAccessKey, secret.SessionToken)), HTTPClient: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, func(o *s3.Options) {
		if c.Endpoint != "" {
			o.BaseEndpoint = aws.String(c.Endpoint)
			o.UsePathStyle = true
		}
	})
	return client, tr
}

// newStorage builds a client per call when pool is nil. With a pool, clients
// and their keep-alive transports are shared by (endpoint, region, credential).
func newStorage(pool *clientPool, c archiveConfig, credential quivrplugin.Credential) (*storage, error) {
	secret, err := decodeStorageSecret(credential)
	if err != nil {
		return nil, err
	}
	if pool != nil {
		client, tr := pool.get(c, secret)
		return &storage{client: client, cfg: c, transport: tr, pooled: true}, nil
	}
	client, tr := buildClient(c, secret)
	return &storage{client: client, cfg: c, transport: tr}, nil
}

const maxPooledClients = 16

// clientPoolKey is a keyed MAC, never the credential itself: the pool holds
// no raw secret outside the SDK provider, and keys are not comparable across
// processes or with an offline dictionary of plain SHA-256 digests.
type clientPoolKey [sha256.Size]byte

type pooledClient struct {
	client    *s3.Client
	transport *http.Transport
	used      uint64
}

type clientPool struct {
	mu      sync.Mutex
	salt    [32]byte
	max     int
	tick    uint64
	entries map[clientPoolKey]*pooledClient
}

func newClientPool(limit int) *clientPool {
	p := &clientPool{max: max(1, limit), entries: map[clientPoolKey]*pooledClient{}}
	_, _ = rand.Read(p.salt[:])
	return p
}

func (p *clientPool) key(c archiveConfig, secret storageSecret) clientPoolKey {
	mac := hmac.New(sha256.New, p.salt[:])
	// Length prefixes keep field boundaries unambiguous.
	for _, field := range []string{c.Endpoint, c.Region, secret.AccessKeyID, secret.SecretAccessKey, secret.SessionToken} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(field)))
		mac.Write(n[:])
		mac.Write([]byte(field))
	}
	var k clientPoolKey
	copy(k[:], mac.Sum(nil))
	return k
}

func (p *clientPool) get(c archiveConfig, secret storageSecret) (*s3.Client, *http.Transport) {
	k := p.key(c, secret)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tick++
	if e := p.entries[k]; e != nil {
		e.used = p.tick
		return e.client, e.transport
	}
	// Loop: the bound holds even if max shrank or entries were added elsewhere.
	for len(p.entries) >= p.max {
		var oldest clientPoolKey
		var victim *pooledClient
		for key, e := range p.entries {
			if victim == nil || e.used < victim.used {
				oldest, victim = key, e
			}
		}
		delete(p.entries, oldest)
		// In-flight requests keep their connections; only idle ones close now.
		victim.transport.CloseIdleConnections()
	}
	client, tr := buildClient(c, secret)
	p.entries[k] = &pooledClient{client: client, transport: tr, used: p.tick}
	return client, tr
}

func (p *clientPool) len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// close drops every client (and with it the only references to their
// credential providers) and closes idle connections.
func (p *clientPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, e := range p.entries {
		e.transport.CloseIdleConnections()
		delete(p.entries, k)
	}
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
			return quivrplugin.SourceError("archive_changed", "the archive changed after its checkpoint was recorded")
		case "NoSuchKey", "NotFound", "NoSuchBucket":
			return quivrplugin.SourceError("archive_missing", "the archive or bucket is unavailable")
		}
	}
	return quivrplugin.TransientError("storage_unavailable", "object storage did not complete the request")
}
func (s *storage) archivesAfter(ctx context.Context, after string, limit int) ([]object, error) {
	input := &s3.ListObjectsV2Input{Bucket: aws.String(s.cfg.Bucket), Prefix: aws.String(s.cfg.Prefix), MaxKeys: aws.Int32(1000)}
	if after != "" {
		input.StartAfter = aws.String(after)
	}
	pages := s3.NewListObjectsV2Paginator(s.client, input)
	var archives []object
	for pages.HasMorePages() {
		p, err := pages.NextPage(ctx)
		if err != nil {
			return nil, storageError(err)
		}
		for _, entry := range p.Contents {
			key := aws.ToString(entry.Key)
			if s.cfg.acceptsArchive(key) {
				if len(key) > 512 || len(aws.ToString(entry.ETag)) > 256 || aws.ToString(entry.ETag) == "" {
					return nil, quivrplugin.SourceError("unsupported_archive_identity", "archive key or ETag exceeds the reference bound")
				}
				archives = append(archives, object{key, aws.ToString(entry.ETag), aws.ToInt64(entry.Size)})
				if len(archives) == limit {
					return archives, nil
				}
			}
		}
	}
	return archives, nil
}
func (s *storage) head(ctx context.Context, key, etag string) (object, error) {
	in := &s3.HeadObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(key)}
	if etag != "" {
		in.IfMatch = aws.String(etag)
	}
	p, err := s.client.HeadObject(ctx, in)
	if err != nil {
		return object{}, storageError(err)
	}
	if etag != "" && aws.ToString(p.ETag) != etag {
		return object{}, quivrplugin.SourceError("archive_changed", "archive identity no longer matches the checkpoint")
	}
	return object{key, aws.ToString(p.ETag), aws.ToInt64(p.ContentLength)}, nil
}
func (s *storage) open(ctx context.Context, obj object, byteRange string) (io.ReadCloser, error) {
	in := &s3.GetObjectInput{Bucket: aws.String(s.cfg.Bucket), Key: aws.String(obj.Key), IfMatch: aws.String(obj.ETag)}
	if byteRange != "" {
		in.Range = aws.String(byteRange)
	}
	p, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, storageError(err)
	}
	if aws.ToString(p.ETag) != obj.ETag {
		p.Body.Close()
		return nil, quivrplugin.SourceError("archive_changed", "archive identity no longer matches the checkpoint")
	}
	if byteRange != "" && aws.ToString(p.ContentRange) != fmt.Sprintf("bytes %s/%d", strings.TrimPrefix(byteRange, "bytes="), obj.Size) {
		p.Body.Close()
		return nil, quivrplugin.SourceError("archive_range_unsupported", "storage did not return the requested archive range")
	}
	return p.Body, nil
}

func (s *storage) close() {
	if !s.pooled {
		s.transport.CloseIdleConnections()
	}
}
