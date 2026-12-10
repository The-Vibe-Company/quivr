// Package azureblob stores Quivr-owned objects in one private Azure Blob container.
package azureblob

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

type Config struct {
	Endpoint  string `json:"endpoint"`
	Container string `json:"container"`
}

type Store struct {
	service     *service.Client
	container   *container.Client
	transport   *http.Transport
	name        string
	baseBlobURL string
	metrics     atomic.Pointer[telemetry.DependencyMetrics]

	stagingDeletes chan struct{}

	delegationMu     sync.Mutex
	delegation       atomic.Pointer[delegationKey]
	refreshing       atomic.Bool
	nextRefreshAfter atomic.Int64
	refreshMu        sync.Mutex
	closed           bool
	refreshWG        sync.WaitGroup
	lifecycle        context.Context
	stop             context.CancelFunc
	now              func() time.Time
	fetchDelegation  func(context.Context, service.KeyInfo) (*service.UserDelegationCredential, error)
}

// New authenticates with the projected Microsoft Entra workload identity.
func New(cfg Config) (*Store, error) {
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" ||
		endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, errors.New("Azure Blob endpoint must be an HTTPS storage account origin")
	}
	if !validContainer(cfg.Container) {
		return nil, errors.New("invalid Azure Blob container name")
	}
	credential, err := azidentity.NewWorkloadIdentityCredential(nil)
	if err != nil {
		return nil, errors.New("Azure workload identity requires AZURE_CLIENT_ID, AZURE_TENANT_ID and AZURE_FEDERATED_TOKEN_FILE")
	}
	transport := outbound.Transport(nil)
	transport.DisableCompression = true
	return newStore(cfg, credential, transport)
}

func validContainer(name string) bool {
	if len(name) < 3 || len(name) > 63 || strings.Contains(name, "--") || name[0] == '-' || name[len(name)-1] == '-' {
		return false
	}
	for _, r := range name {
		if r != '-' && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func newStore(cfg Config, credential azcore.TokenCredential, transport http.RoundTripper) (*Store, error) {
	tuned := tuneBlobTransport(transport)
	client, err := service.NewClient(cfg.Endpoint, credential, &service.ClientOptions{ClientOptions: azcore.ClientOptions{
		Transport: &http.Client{
			Transport:     telemetry.Transport(tuned, "azureblob.request"),
			CheckRedirect: outbound.CheckRedirect,
		},
		Retry: policy.RetryOptions{MaxRetries: 2},
	}})
	if err != nil {
		return nil, errors.New("Azure Blob client setup failed")
	}
	objects := client.NewContainerClient(cfg.Container)
	base, err := url.Parse(objects.URL())
	if err != nil || base.Scheme != "https" || base.Hostname() == "" ||
		base.User != nil || base.ForceQuery || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("invalid Azure Blob container URL")
	}
	lifecycle, stop := context.WithCancel(context.Background())
	blobTransport, _ := tuned.(*http.Transport)
	return &Store{
		service: client, container: objects, transport: blobTransport, name: cfg.Container,
		baseBlobURL: base.String() + "/", stagingDeletes: make(chan struct{}, 16),
		lifecycle: lifecycle, stop: stop, now: time.Now,
		fetchDelegation: func(ctx context.Context, info service.KeyInfo) (*service.UserDelegationCredential, error) {
			return client.GetUserDelegationCredential(ctx, info, nil)
		},
	}, nil
}

func (s *Store) SetMetrics(m *telemetry.DependencyMetrics) {
	s.metrics.Store(m)
}

func (s *Store) recordCall(op string) {
	s.metrics.Load().Record(telemetry.DependencyAzureBlob, telemetry.ProtocolHTTP, op)
}

const (
	requestTimeout    = 5 * time.Second
	transferFloorRate = 512 << 10
	canonicalLimit    = 2 << 20

	// blobHTTP1Connections matches content's blob read fan-out so a cold
	// hydration wave does not queue on the HTTP/1.1 connection pool.
	blobHTTP1Connections = 128
)

func tuneBlobTransport(transport http.RoundTripper) http.RoundTripper {
	t, ok := transport.(*http.Transport)
	if !ok {
		return transport
	}
	tuned := t.Clone()
	tuned.ForceAttemptHTTP2 = false
	tuned.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	tuned.IdleConnTimeout = 5 * time.Minute
	tuned.MaxIdleConnsPerHost = blobHTTP1Connections
	if tuned.MaxIdleConns > 0 && tuned.MaxIdleConns < blobHTTP1Connections {
		tuned.MaxIdleConns = blobHTTP1Connections
	}
	tuned.MaxConnsPerHost = blobHTTP1Connections
	return tuned
}

func transferTimeout(size int64) time.Duration {
	// Divide first to keep large streaming sizes from overflowing.
	return requestTimeout + time.Duration(min(size, 1<<40)/transferFloorRate)*time.Second
}

// Bootstrap checks the deployment-provisioned container.
func (s *Store) Bootstrap(ctx context.Context) error { return s.Ready(ctx) }

// Warm fetches the user delegation key so the first signed reference avoids a
// cold round trip. It is best-effort and safe to call more than once.
func (s *Store) Warm(ctx context.Context) {
	s.refreshMu.Lock()
	closed := s.closed
	s.refreshMu.Unlock()
	if closed || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	stop := context.AfterFunc(s.lifecycle, cancel)
	defer stop()
	now := s.now()
	_, _ = s.renewDelegation(ctx, now, now.Add(delegationRefreshWindow))
}

// Close stops background credential refreshes and waits for them to exit.
func (s *Store) Close() error {
	s.refreshMu.Lock()
	if !s.closed {
		s.closed = true
		s.stop()
	}
	s.refreshMu.Unlock()
	s.refreshWG.Wait()
	if s.transport != nil {
		s.transport.CloseIdleConnections()
	}
	return nil
}

func (s *Store) Ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	s.recordCall(telemetry.OpBucket)
	if _, err := s.container.GetProperties(ctx, nil); err != nil {
		return errors.New("Azure Blob container unavailable")
	}
	return nil
}

func (s *Store) Put(ctx context.Context, org string, data []byte) (content.Blob, error) {
	return s.put(ctx, org, data, canonicalLimit)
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
	// Azure validates Content-MD5 on Put Blob. SHA-256 remains the engine's
	// identity and is checked on reads and any ambiguous write outcome.
	checksum := md5.Sum(data)
	putCtx, cancel := context.WithTimeout(ctx, transferTimeout(b.Size))
	s.recordCall(telemetry.OpPutObject)
	result, err := s.container.NewBlockBlobClient(b.Key).Upload(putCtx, streaming.NopCloser(bytes.NewReader(data)), &blockblob.UploadOptions{
		HTTPHeaders:             &blob.HTTPHeaders{BlobContentType: &mediaType},
		Metadata:                map[string]*string{"sha256": &b.SHA256},
		TransactionalValidation: blob.TransferValidationTypeMD5(checksum[:]),
		AccessConditions:        createOnly(),
	})
	cancel()
	if err == nil && bytes.Equal(result.ContentMD5, checksum[:]) {
		return nil
	}
	if err := s.verifyStored(ctx, b, verifyType); err != nil {
		if errors.Is(err, content.ErrArtifactCorrupt) {
			return fmt.Errorf("immutable Azure Blob differs from its identity: %w", err)
		}
		return errors.New("immutable Azure Blob could not be verified")
	}
	return nil
}

func (s *Store) Read(ctx context.Context, b content.Blob) ([]byte, error) {
	return s.ReadVerified(ctx, b)
}

// ReadVerified returns a buffered object only after the streaming verifier
// has checked its entire size and SHA-256.
func (s *Store) ReadVerified(ctx context.Context, b content.Blob) ([]byte, error) {
	return s.read(ctx, b, canonicalLimit)
}

func (s *Store) ReadVectorFile(ctx context.Context, b content.Blob) ([]byte, error) {
	return s.read(ctx, b, content.MaxVectorFileBytes)
}

func (s *Store) read(ctx context.Context, b content.Blob, limit int64) ([]byte, error) {
	defer telemetry.MeasureDerive(ctx, telemetry.DeriveBlobRead)()
	if b.Size < 0 || b.Size > limit {
		return nil, errors.New("unsupported canonical object size")
	}
	stream, _, err := s.openVerified(ctx, b, "")
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	data := make([]byte, b.Size)
	if b.Size == 0 {
		_, err = io.Copy(io.Discard, stream)
	} else {
		_, err = io.ReadFull(stream, data)
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (s *Store) OpenVerified(ctx context.Context, b content.Blob) (io.ReadCloser, error) {
	if b.Size < 1 {
		return nil, errors.New("unsupported object size")
	}
	body, _, err := s.openVerified(ctx, b, "")
	return body, err
}

func (s *Store) openVerified(ctx context.Context, b content.Blob, mediaType string) (io.ReadCloser, *azcore.ETag, error) {
	ctx, cancel := context.WithTimeout(ctx, transferTimeout(b.Size))
	obj, err := s.download(ctx, b.Key, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	body := cancelOnClose{obj.Body, cancel}
	if obj.ContentLength == nil || *obj.ContentLength != b.Size ||
		(mediaType != "" && (obj.ContentType == nil || *obj.ContentType != mediaType)) {
		body.Close()
		return nil, obj.ETag, content.ErrArtifactCorrupt
	}
	return content.VerifiedReader(body, b), obj.ETag, nil
}

func (s *Store) verifyStored(ctx context.Context, b content.Blob, mediaType string) error {
	body, _, err := s.openVerified(ctx, b, mediaType)
	if err != nil {
		return err
	}
	defer body.Close()
	_, err = io.Copy(io.Discard, body)
	return err
}

func (s *Store) download(ctx context.Context, key string, options *blob.DownloadStreamOptions) (blob.DownloadStreamResponse, error) {
	if key == "" {
		return blob.DownloadStreamResponse{}, errors.New("object key is required")
	}
	s.recordCall(telemetry.OpGetObject)
	result, err := s.container.NewBlobClient(key).DownloadStream(ctx, options)
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return result, content.ErrArtifactMissing
	}
	if err != nil {
		return result, errors.New("Azure Blob object unavailable")
	}
	return result, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	defer c.cancel()
	return c.ReadCloser.Close()
}

func createOnly() *blob.AccessConditions {
	return &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: ptr(azcore.ETagAny)}}
}

func ptr[T any](value T) *T { return &value }
