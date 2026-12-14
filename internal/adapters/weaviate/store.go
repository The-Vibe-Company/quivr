package weaviate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"golang.org/x/sync/semaphore"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

type Store struct {
	grpc       pb.WeaviateClient
	Endpoint   string
	Client     *http.Client
	apiKey     string
	Visibility visibility.Resolver
	Modalities content.CorpusModalityResolver
	// PurgeTimeout bounds each purge selection/delete request independently of search.
	PurgeTimeout time.Duration
	purgeBatch   atomic.Int64
	purgeLimit   atomic.Int64
	// LegacySpace is the built-in space, whose named vector keeps the name it
	// had before named spaces (legacyVector), so generations built before and
	// after them stay searchable in one query.
	LegacySpace string
	// DefaultIndex configures the legacy named vector created and reconciled
	// during Bootstrap. Nil preserves the bare adapter's historical settings.
	DefaultIndex *content.VectorIndex
	// RuntimeIndex supplies deployment-wide query settings by space key. Set
	// before use. A new process reconciles each collection and vector on demand.
	RuntimeIndex func(space string) content.VectorIndex
	// LockVectorSchema serializes class schema updates across processes.
	LockVectorSchema func(context.Context, string) (func(), error)
	// GenerationShards resolves the virtual sub-tenant count a tenant-backed
	// generation records (content.Generation.ShardCount) for lifecycle calls
	// that name a generation only by id: provisioning, activity, purges. Nil
	// keeps every such generation in its single legacy tenant. Calls that
	// receive the generation read its count directly.
	GenerationShards func(ctx context.Context, generationID string) (int, error)
	shardMemo        generationShardMemo
	// vectors remembers the named vectors known to exist, by collection.
	vectors               *sync.Map
	vectorNames           vectorNameMemo
	vectorSchema          *semaphore.Weighted
	pathseerSupported     atomic.Bool
	rq1CenteringSupported atomic.Bool
	metadataMu            sync.Mutex
	metadataProperties    map[string]bool
	displaySchemaProbe    map[string]time.Time
	schemaSync            map[string]*semaphore.Weighted
	metrics               atomic.Pointer[telemetry.DependencyMetrics]

	catalogSchemaExpiry atomic.Pointer[time.Time]
	// bulkWrites admits bulk-class gRPC batch writes; nil admits all.
	bulkWrites *semaphore.Weighted
	// publishes coalesces bulk-class Publish calls; nil publishes each alone.
	publishes *publishCoalescer
	// embeddings coalesces bulk-class PublishEmbeddings calls; nil publishes
	// each alone.
	embeddings *embeddingCoalescer
}

func New(endpoint string, apiKey ...string) *Store {
	return newStore(endpoint, outbound.DefaultTransport(), apiKey)
}

func newStore(endpoint string, transport http.RoundTripper, apiKey []string) *Store {
	store := &Store{Endpoint: strings.TrimRight(endpoint, "/"), vectors: &sync.Map{}, vectorSchema: semaphore.NewWeighted(1), bulkWrites: semaphore.NewWeighted(bulkWriteConcurrency)}
	store.publishes = newPublishCoalescer(store, publishCoalesceDocs, publishCoalesceWait)
	store.embeddings = newEmbeddingCoalescer(store, publishCoalesceDocs, publishCoalesceWait)
	store.Client = &http.Client{Timeout: 4 * time.Second, Transport: telemetry.Transport(store.countRequests(integrationTransport{base: store.authenticate(transport, apiKey)}), "weaviate.request")}
	if store.apiKey != "" {
		store.Client.CheckRedirect = outbound.CheckRedirect
	}
	return store
}

func (s *Store) Ready(ctx context.Context) error {
	_, err := s.call(ctx, "GET", "/v1/.well-known/ready", nil, nil)
	return err
}

// Close publishes the documents and embeddings waiting in a bulk window now
// and returns once every waiting caller has its result. Later calls publish
// one at a time.
func (s *Store) Close() {
	s.publishes.close()
	s.embeddings.close()
}

func (s *Store) call(ctx context.Context, method, path string, in, out any) (int, error) {
	return s.callLimit(ctx, method, path, in, out, 2<<20)
}

var errResponseLimit = errors.New("projection response exceeds byte limit")

const maxPooledResponseBuf = 512 << 10

var responseBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4<<10))
	},
}

func (s *Store) callLimit(ctx context.Context, method, path string, in, out any, responseLimit int64) (int, error) {
	body, err := requestBody(in)
	if err != nil {
		return 0, err
	}
	return s.send(ctx, s.controlPlaneClient(method, path), method, path, body, out, responseLimit)
}

// controlPlaneTimeout is the least time a schema or tenant change may take.
// A large multi-node cluster commits such a change through consensus and can
// exceed the read timeout while it does; a request timeout configured above
// this is kept as is.
const controlPlaneTimeout = 30 * time.Second

// controlPlaneClient extends the request timeout of a schema or tenant change
// to controlPlaneTimeout. Reads and an unbounded timeout stay as configured.
func (s *Store) controlPlaneClient(method, path string) *http.Client {
	client := s.Client
	if method == http.MethodGet || method == http.MethodHead || !strings.HasPrefix(path, "/v1/schema") || client.Timeout <= 0 || client.Timeout >= controlPlaneTimeout {
		return client
	}
	extended := *client
	extended.Timeout = controlPlaneTimeout
	return &extended
}

// writeCall sends a write whose deadline grows with its encoded size.
func (s *Store) writeCall(ctx context.Context, method, path string, in, out any) (int, error) {
	body, err := requestBody(in)
	if err != nil {
		return 0, err
	}
	client := s.Client
	if timeout := s.writeTimeout(len(body)); timeout != client.Timeout {
		sized := *client
		sized.Timeout = timeout
		client = &sized
	}
	return s.send(ctx, client, method, path, body, out, 2<<20)
}

func requestBody(in any) ([]byte, error) {
	if in == nil {
		return nil, nil
	}
	return json.Marshal(in)
}

// writeThroughputFloor is the slowest sustained upload, in bytes per second,
// a write deadline allows on top of the request timeout.
const writeThroughputFloor = 1 << 20

// maxWriteTimeout caps a size-scaled write deadline; a request timeout
// configured above it is kept as is.
const maxWriteTimeout = 60 * time.Second

// writeTimeout extends the request timeout by the time size bytes take at
// writeThroughputFloor. A zero request timeout stays unbounded.
func (s *Store) writeTimeout(size int) time.Duration {
	base := s.Client.Timeout
	if base <= 0 || size <= 0 {
		return base
	}
	transfer := time.Duration(size/writeThroughputFloor)*time.Second +
		time.Duration(size%writeThroughputFloor)*time.Second/writeThroughputFloor
	return min(base+transfer, max(base, maxWriteTimeout))
}

func (s *Store) send(ctx context.Context, client *http.Client, method, path string, body []byte, out any, responseLimit int64) (int, error) {
	if shardFanoutFrom(ctx) != nil && !strings.HasPrefix(path, "/v1/schema") && path != "/v1/meta" {
		return 0, errUnshardedRead
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Endpoint+path, bytes.NewReader(body))
	if err != nil {
		return 0, s.safeError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		failure := errors.New("projection request failed")
		if ctx.Err() != nil {
			return 0, errors.Join(failure, ctx.Err())
		}
		// A response accompanying an error means the client refused a redirect.
		if res != nil {
			return 0, failure
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			return 0, errors.Join(failure, workqueue.DependencyTimeout)
		}
		var op *net.OpError
		if (errors.As(err, &op) && (op.Op == "dial" || op.Op == "connect" || op.Op == "proxyconnect")) ||
			errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
			errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, errors.Join(failure, workqueue.DependencyUnavailable)
		}
		return 0, failure
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		failure := errors.New("projection request failed")
		switch res.StatusCode {
		case http.StatusTooManyRequests:
			return res.StatusCode, errors.Join(failure, workqueue.ProviderThrottled)
		case http.StatusBadGateway, http.StatusServiceUnavailable:
			return res.StatusCode, errors.Join(failure, workqueue.DependencyUnavailable)
		case http.StatusRequestTimeout, http.StatusGatewayTimeout:
			return res.StatusCode, errors.Join(failure, workqueue.DependencyTimeout)
		}
		return res.StatusCode, failure
	}
	if out != nil {
		buf := responseBufPool.Get().(*bytes.Buffer)
		buf.Reset()
		limited := &io.LimitedReader{R: res.Body, N: responseLimit}
		_, readErr := buf.ReadFrom(limited)
		if readErr != nil {
			err = readErr
		} else {
			err = json.Unmarshal(buf.Bytes(), out)
		}
		if err != nil && limited.N == 0 {
			err = errResponseLimit
		}
		if buf.Cap() <= maxPooledResponseBuf {
			buf.Reset()
			responseBufPool.Put(buf)
		}
	}
	return res.StatusCode, s.safeError(err)
}
