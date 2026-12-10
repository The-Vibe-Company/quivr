package s3

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// OpenVerified streams a stored immutable object of any verified size, such
// as an uploaded Blob, without buffering it. The reader fails before handing
// over its final bytes unless they are exactly b (content.VerifiedReader).
func (s *Store) OpenVerified(ctx context.Context, b content.Blob) (io.ReadCloser, error) {
	if b.Size < 1 {
		return nil, errors.New("unsupported object size")
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(b.Size))
	s.recordCall(telemetry.OpGetObject)
	object, err := s.blobClient.GetObject(ctx, &awss3.GetObjectInput{Bucket: s.bucketPtr, Key: &b.Key})
	var missing *types.NoSuchKey
	switch {
	case errors.As(err, &missing):
		cancel()
		return nil, fmt.Errorf("S3 object absent: %w", content.ErrArtifactMissing)
	case err != nil:
		cancel()
		return nil, errors.New("S3 object unavailable")
	case object.ContentLength != nil && *object.ContentLength != b.Size:
		cancel()
		object.Body.Close()
		return nil, fmt.Errorf("S3 object size differs from its identity: %w", content.ErrArtifactCorrupt)
	}
	return content.VerifiedReader(cancelOnClose{object.Body, cancel}, b), nil
}

// cancelOnClose releases the transfer deadline with the body.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
