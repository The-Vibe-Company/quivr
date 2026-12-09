package azureblob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

// ReadRange opens exactly count bytes of an object starting at offset.
func (s *Store) ReadRange(ctx context.Context, key string, offset, count int64) (io.ReadCloser, error) {
	if offset < 0 || count <= 0 || offset > math.MaxInt64-count {
		return nil, errors.New("invalid object byte range")
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(count))
	obj, err := s.download(ctx, key, &blob.DownloadStreamOptions{Range: blob.HTTPRange{Offset: offset, Count: count}})
	if err != nil {
		cancel()
		return nil, err
	}
	body := cancelOnClose{obj.Body, cancel}
	var scratch [48]byte
	prefix := append(scratch[:0], "bytes "...)
	prefix = strconv.AppendInt(prefix, offset, 10)
	prefix = strconv.AppendInt(append(prefix, '-'), offset+count-1, 10)
	prefix = append(prefix, '/')
	if obj.ContentLength == nil || *obj.ContentLength != count || obj.ContentRange == nil ||
		!strings.HasPrefix(*obj.ContentRange, string(prefix)) {
		body.Close()
		return nil, errors.New("Azure Blob returned an unexpected byte range")
	}
	return body, nil
}

func (s *Store) ReadThumbnail(ctx context.Context, key string, maxBytes int64) ([]byte, error) {
	if maxBytes < 1 || maxBytes == math.MaxInt64 {
		return nil, errors.New("invalid thumbnail read request")
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(maxBytes))
	defer cancel()
	obj, err := s.download(ctx, key, nil)
	if err != nil {
		return nil, err
	}
	defer obj.Body.Close()
	reader := io.Reader(obj.Body)
	if obj.ContentLength != nil {
		n := *obj.ContentLength
		if n > maxBytes {
			return nil, errors.New("thumbnail object exceeds size limit")
		}
		if n >= 0 && n <= math.MaxInt {
			data := make([]byte, n)
			if _, err := io.ReadFull(reader, data); err != nil {
				return nil, errors.New("thumbnail read failed")
			}
			var extra [1]byte
			switch _, err := io.ReadFull(reader, extra[:]); err {
			case io.EOF:
				return data, nil
			case nil:
				if n == maxBytes {
					return nil, errors.New("thumbnail object exceeds size limit")
				}
				// Reuse the bounded read if the length understated the body.
				reader = io.MultiReader(bytes.NewReader(data), bytes.NewReader(extra[:]), reader)
			default:
				return nil, errors.New("thumbnail read failed")
			}
		}
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, errors.New("thumbnail read failed")
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("thumbnail object exceeds size limit")
	}
	return data, nil
}

// Delete removes the current object. An absent object is already deleted.
func (s *Store) Delete(ctx context.Context, key string) error {
	return s.delete(ctx, key, nil)
}

func (s *Store) delete(ctx context.Context, key string, options *blob.DeleteOptions) error {
	if key == "" {
		return errors.New("object key is required")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	s.recordCall(telemetry.OpDelete)
	_, err := s.container.NewBlobClient(key).Delete(ctx, options)
	if err == nil || bloberror.HasCode(err, bloberror.BlobNotFound) {
		return nil
	}
	var response *azcore.ResponseError
	if options != nil && errors.As(err, &response) &&
		(response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusPreconditionFailed) {
		// Staging disappeared or was replaced after verification opened it.
		return nil
	}
	return errors.New("Azure Blob delete failed")
}

// ListPrefix returns live keys matching prefix, including all pages.
func (s *Store) ListPrefix(ctx context.Context, prefix string) ([]string, error) {
	pager := s.container.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{Prefix: &prefix})
	var keys []string
	for pager.More() {
		s.recordCall(telemetry.OpListObjects)
		pageCtx, cancel := context.WithTimeout(ctx, requestTimeout)
		page, err := pager.NextPage(pageCtx)
		cancel()
		if err != nil {
			return nil, errors.New("Azure Blob list failed")
		}
		for _, item := range page.Segment.BlobItems {
			keys = append(keys, *item.Name)
		}
	}
	return keys, nil
}
