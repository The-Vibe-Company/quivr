package s3

import (
	"context"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ReadRange opens exactly count bytes of an object starting at offset.
func (s *Store) ReadRange(ctx context.Context, key string, offset, count int64) (io.ReadCloser, error) {
	if key == "" || offset < 0 || count <= 0 || offset > math.MaxInt64-count {
		return nil, errors.New("invalid object byte range")
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(count))
	s.recordCall(telemetry.OpGetObject)
	end := offset + count - 1
	const rangePrefix = "bytes="
	var buf [len(rangePrefix) + 19 + 1 + 19 + 1]byte
	header := append(buf[:0], rangePrefix...)
	header = strconv.AppendInt(header, offset, 10)
	header = append(header, '-')
	header = strconv.AppendInt(header, end, 10)
	rangeHeader := string(header)
	obj, err := s.blobClient.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(s.bucket), Key: &key, Range: &rangeHeader,
	})
	if err != nil {
		cancel()
		var missing *types.NoSuchKey
		if errors.As(err, &missing) {
			return nil, content.ErrArtifactMissing
		}
		return nil, errors.New("S3 object range unavailable")
	}
	body := cancelOnClose{obj.Body, cancel}
	header[len(rangePrefix)-1] = ' '
	header = append(header, '/')
	if aws.ToInt64(obj.ContentLength) != count ||
		!strings.HasPrefix(aws.ToString(obj.ContentRange), string(header)) {
		body.Close()
		return nil, errors.New("S3 returned an unexpected byte range")
	}
	return body, nil
}

// Delete removes the current object. An absent object is already deleted.
func (s *Store) Delete(ctx context.Context, key string) error {
	if key == "" {
		return errors.New("object key is required")
	}
	s.recordCall(telemetry.OpDelete)
	_, err := s.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: &key})
	if err != nil {
		return errors.New("S3 object delete failed")
	}
	return nil
}

// ListPrefix returns live keys matching prefix, including all pages.
func (s *Store) ListPrefix(ctx context.Context, prefix string) ([]string, error) {
	pager := awss3.NewListObjectsV2Paginator(s.client, &awss3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: &prefix})
	var keys []string
	for pager.HasMorePages() {
		s.recordCall(telemetry.OpListObjects)
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, errors.New("S3 object list failed")
		}
		for _, item := range page.Contents {
			keys = append(keys, aws.ToString(item.Key))
		}
	}
	return keys, nil
}
