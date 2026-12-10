package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type Config struct {
	Endpoint  string `json:"endpoint"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	Bucket    string `json:"bucket"`
}
type Store struct {
	client    *awss3.Client
	presigner *awss3.PresignClient
	// blobClient has no client-wide timeout: each blob transfer carries a
	// deadline sized by transferTimeout.
	blobClient *awss3.Client
	bucket     string
	// bucketPtr is the immutable bucket name pointer shared by every request
	// input, avoiding an allocation per operation.
	bucketPtr *string
	metrics   atomic.Pointer[telemetry.DependencyMetrics]
}

// SetMetrics attaches process-local dependency call counters to this store.
func (s *Store) SetMetrics(m *telemetry.DependencyMetrics) {
	if s != nil {
		s.metrics.Store(m)
	}
}

func (s *Store) recordCall(op string) {
	if m := s.metrics.Load(); m != nil {
		m.Record(telemetry.DependencyS3, telemetry.ProtocolHTTP, op)
	}
}

func New(cfg Config) *Store { return newWithTransport(cfg, outbound.Transport(nil)) }

// Canonical hydration fans out across blobs. Retain connections between batches;
// the default two idle connections churn ephemeral ports under concurrent searches.
const canonicalIdleConnections = 128

func newWithTransport(cfg Config, transport *http.Transport) *Store {
	transport.MaxIdleConnsPerHost = canonicalIdleConnections
	transport.MaxIdleConns = canonicalIdleConnections
	client := awss3.NewFromConfig(aws.Config{Region: "us-east-1", Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")), HTTPClient: &http.Client{Timeout: requestTimeout, Transport: telemetry.Transport(transport, "s3.request"), CheckRedirect: outbound.CheckRedirect}}, func(o *awss3.Options) { o.BaseEndpoint = aws.String(cfg.Endpoint); o.UsePathStyle = true })
	blobClient := awss3.New(client.Options(), func(o *awss3.Options) {
		httpClient := *o.HTTPClient.(*http.Client)
		httpClient.Timeout = 0
		o.HTTPClient = &httpClient
	})
	bucket := cfg.Bucket
	return &Store{client: client, presigner: awss3.NewPresignClient(client), blobClient: blobClient, bucket: bucket, bucketPtr: &bucket}
}

// A fixed bound times out large blobs on a slow link; no bound lets a stalled
// connection hold a transfer until the caller gives up. Blob transfers get the
// control-request bound plus the time to move their bytes at a floor rate, and
// still end earlier when the caller's deadline does.
const (
	requestTimeout    = 5 * time.Second
	transferFloorRate = 512 << 10 // bytes per second
)

// ifNoneMatch is shared by every create-only write; request inputs read it but
// never mutate it.
var ifNoneMatch = "*"

func transferTimeout(size int64) time.Duration {
	seconds := size / transferFloorRate
	if seconds >= int64((time.Duration(math.MaxInt64)-requestTimeout)/time.Second) {
		return time.Duration(math.MaxInt64)
	}
	fraction := time.Duration(size%transferFloorRate) * time.Second / transferFloorRate
	return requestTimeout + time.Duration(seconds)*time.Second + fraction
}
func (s *Store) Bootstrap(ctx context.Context) error {
	s.recordCall(telemetry.OpBucket)
	if _, err := s.client.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: s.bucketPtr}); err == nil {
		return nil
	}
	s.recordCall(telemetry.OpBucket)
	if _, err := s.client.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: s.bucketPtr}); err != nil {
		return errors.New("S3 bucket bootstrap unavailable")
	}
	return nil
}
func (s *Store) Ready(ctx context.Context) error {
	s.recordCall(telemetry.OpBucket)
	_, err := s.client.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: s.bucketPtr})
	return err
}
func (s *Store) Put(ctx context.Context, org string, data []byte) (content.Blob, error) {
	return s.put(ctx, org, data, 2<<20)
}

func (s *Store) PutVectorFile(ctx context.Context, org string, data []byte) (content.Blob, error) {
	return s.put(ctx, org, data, content.MaxVectorFileBytes)
}

func (s *Store) put(ctx context.Context, org string, data []byte, limit int64) (content.Blob, error) {
	if int64(len(data)) > limit {
		return content.Blob{}, content.ErrInvalid
	}
	digest := content.Hash(data)
	b := content.Blob{Key: content.Hash([]byte(org)) + "/sha256/" + digest, SHA256: digest, Size: int64(len(data))}
	if err := s.putImmutable(ctx, b, data, "application/octet-stream", ""); err != nil {
		return content.Blob{}, err
	}
	return b, nil
}

func (s *Store) PutVerifiedAttachment(ctx context.Context, b content.VerifiedBlob, data []byte) error {
	return s.putImmutable(ctx, b.Blob, data, b.MediaType, b.MediaType)
}

func (s *Store) putImmutable(ctx context.Context, b content.Blob, data []byte, mediaType, verifyType string) error {
	checksum, ok := checksumBase64(b.SHA256)
	if !ok {
		// Preserve the legacy partial decode for a malformed digest.
		sum, _ := hex.DecodeString(b.SHA256)
		checksum = base64.StdEncoding.EncodeToString(sum)
	}
	s.recordCall(telemetry.OpPutObject)
	putCtx, cancel := context.WithTimeout(ctx, transferTimeout(b.Size))
	written, err := s.blobClient.PutObject(putCtx, &awss3.PutObjectInput{Bucket: s.bucketPtr, Key: &b.Key, Body: bytes.NewReader(data), ContentLength: &b.Size, ContentType: &mediaType, ChecksumSHA256: &checksum, IfNoneMatch: &ifNoneMatch, Metadata: map[string]string{"sha256": b.SHA256}})
	cancel()
	// S3 refuses a body that does not match the supplied SHA-256 and echoes the
	// checksum it validated. A created object acknowledged with that checksum
	// holds exactly these bytes. Every other outcome — a lost or reset response,
	// a 5xx, 412 for an existing key, a store that ignores checksums — must
	// prove the immutable bytes by reading them back.
	if err == nil && acknowledgedChecksum(written, checksum) {
		return nil
	}
	if _, err = s.readObject(ctx, b, verifyType); err != nil {
		if errors.Is(err, content.ErrArtifactCorrupt) {
			return fmt.Errorf("immutable S3 object could not be verified: %w", err)
		}
		return errors.New("immutable S3 object could not be verified")
	}
	return nil
}

func acknowledgedChecksum(out *awss3.PutObjectOutput, checksum string) bool {
	// A composite checksum digests parts, not the complete byte stream.
	return out != nil && aws.ToString(out.ChecksumSHA256) == checksum && out.ChecksumType != types.ChecksumTypeComposite
}

func (s *Store) Read(ctx context.Context, b content.Blob) ([]byte, error) {
	return s.read(ctx, b, 2<<20)
}

func (s *Store) ReadVectorFile(ctx context.Context, b content.Blob) ([]byte, error) {
	return s.read(ctx, b, content.MaxVectorFileBytes)
}

func (s *Store) read(ctx context.Context, b content.Blob, limit int64) ([]byte, error) {
	if b.Size < 0 || b.Size > limit {
		return nil, errors.New("unsupported canonical object size")
	}
	return s.readObject(ctx, b, "")
}

func (s *Store) readObject(ctx context.Context, b content.Blob, mediaType string) ([]byte, error) {
	defer telemetry.MeasureDerive(ctx, telemetry.DeriveBlobRead)()
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(b.Size))
	defer cancel()
	s.recordCall(telemetry.OpGetObject)
	object, err := s.blobClient.GetObject(ctx, &awss3.GetObjectInput{Bucket: s.bucketPtr, Key: &b.Key})
	var missing *types.NoSuchKey
	if errors.As(err, &missing) {
		return nil, fmt.Errorf("canonical S3 object absent: %w", content.ErrArtifactMissing)
	}
	if err != nil {
		return nil, errors.New("canonical S3 object unavailable")
	}
	defer object.Body.Close()
	if mediaType != "" && aws.ToString(object.ContentType) != mediaType {
		return nil, content.ErrArtifactCorrupt
	}
	data, err := readBounded(object.Body, b.Size, aws.ToInt64(object.ContentLength) == b.Size)
	if errors.Is(err, errOversized) {
		return nil, fmt.Errorf("canonical S3 checksum mismatch: %w", content.ErrArtifactCorrupt)
	}
	if err != nil {
		return nil, errors.New("canonical S3 read failed")
	}
	if int64(len(data)) != b.Size || !digestMatchesHex(data, b.SHA256) {
		return nil, fmt.Errorf("canonical S3 checksum mismatch: %w", content.ErrArtifactCorrupt)
	}
	return data, nil
}

// sha256Base64Len is the encoded length of a SHA-256 digest.
const sha256Base64Len = 4 * ((sha256.Size + 2) / 3)

// checksumBase64 converts a hex SHA-256 into the base64 PutObject checksum on
// the stack, avoiding the decoded slice and encoder allocation of the legacy
// hex.DecodeString plus EncodeToString path.
func checksumBase64(digest string) (string, bool) {
	if len(digest) != 2*sha256.Size {
		return "", false
	}
	var raw [sha256.Size]byte
	for i := range raw {
		hi, ok := hexNibble(digest[2*i])
		if !ok {
			return "", false
		}
		lo, ok := hexNibble(digest[2*i+1])
		if !ok {
			return "", false
		}
		raw[i] = hi<<4 | lo
	}
	var encoded [sha256Base64Len]byte
	base64.StdEncoding.Encode(encoded[:], raw[:])
	return string(encoded[:]), true
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// digestMatchesHex reports whether data hashes to the expected lower-case hex
// SHA-256 without allocating an intermediate digest string. The canonical and
// vector hydration paths call it for every read.
func digestMatchesHex(data []byte, want string) bool {
	if len(want) != 2*sha256.Size {
		return false
	}
	sum := sha256.Sum256(data)
	var got [2 * sha256.Size]byte
	hex.Encode(got[:], sum[:])
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// unknownLengthChunk is the first buffer for a body whose declared length does
// not match the expected size; it then doubles up to that size.
const unknownLengthChunk = 1 << 20

var errOversized = errors.New("object larger than its identity")

// readBounded reads at most size bytes and proves the body ends there. When the
// declared length matches, the bytes land in one exact buffer. Otherwise the
// buffer grows with the bytes received and never past size, so a short body
// cannot force a size-byte allocation. A short body returns its bytes without
// error; a body longer than size returns errOversized.
func readBounded(body io.Reader, size int64, declared bool) ([]byte, error) {
	capacity := size
	if !declared {
		capacity = min(size, unknownLengthChunk)
	}
	data := make([]byte, 0, capacity)
	for int64(len(data)) < size {
		if len(data) == cap(data) {
			grown := make([]byte, len(data), min(size, 2*int64(cap(data))))
			copy(grown, data)
			data = grown
		}
		n, err := body.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err == io.EOF {
			return data, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if err := checkBodyEOF(body); err != nil {
		return nil, err
	}
	return data, nil
}

func checkBodyEOF(body io.Reader) error {
	var extra [1]byte
	switch _, err := io.ReadFull(body, extra[:]); err {
	case nil:
		return errOversized
	case io.EOF:
		return nil
	default:
		return err
	}
}
