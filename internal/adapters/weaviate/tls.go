package weaviate

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"

	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

const (
	defaultGRPCPoolSize       = 8
	maxGRPCPoolSize           = 64
	grpcInitialWindowSize     = 8 << 20  // 8 MiB per HTTP/2 stream
	grpcInitialConnWindowSize = 32 << 20 // 32 MiB per HTTP/2 connection
	grpcKeepaliveTime         = 30 * time.Second
	grpcKeepaliveTimeout      = 10 * time.Second
)

var ErrGRPCAddress = errors.New("weaviate_grpc_address must be a host and port")

// ErrGRPCPoolSize rejects a gRPC connection pool size out of range.
var ErrGRPCPoolSize = fmt.Errorf("weaviate gRPC pool size must be 0 (default %d) or between 1 and %d", defaultGRPCPoolSize, maxGRPCPoolSize)

// grpcServiceConfig balances each connection's calls across every address
// the target resolves to. A headless multi-node service resolves to one
// address per node; the default pick_first policy would pin a connection to
// the first of them.
const grpcServiceConfig = `{"loadBalancingConfig":[{"round_robin":{}}]}`

// GRPCOptions tunes the native gRPC client. The zero value keeps the defaults.
type GRPCOptions struct {
	// PoolSize is the connection count of each of the read and bulk pools;
	// zero uses the default of 8.
	PoolSize int
}

func (o GRPCOptions) poolSize() (int, error) {
	switch {
	case o.PoolSize == 0:
		return defaultGRPCPoolSize, nil
	case o.PoolSize < 0 || o.PoolSize > maxGRPCPoolSize:
		return 0, ErrGRPCPoolSize
	}
	return o.PoolSize, nil
}

// grpcConnPool spreads calls round-robin across healthy connections.
type grpcConnPool struct {
	conns       []*grpc.ClientConn
	next        atomic.Uint64
	lastProbeAt atomic.Pointer[time.Time]
}

func isUsableConn(conn *grpc.ClientConn) bool {
	state := conn.GetState()
	return state != connectivity.TransientFailure && state != connectivity.Shutdown
}

func (p *grpcConnPool) pickRoundRobin() *grpc.ClientConn {
	n := len(p.conns)
	start := p.next.Add(1) - 1
	for offset := range uint64(n) {
		conn := p.conns[(start+offset)%uint64(n)]
		if isUsableConn(conn) {
			return conn
		}
	}
	return p.conns[start%uint64(n)]
}

// prepareProbe gives half-open probes a chance to reconnect promptly. Each
// pool resets backoff at most once per cooldown across all breaker scopes.
func (p *grpcConnPool) prepareProbe(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	last := p.lastProbeAt.Load()
	now := time.Now()
	if (last != nil && now.Sub(*last) < defaultBreakerCooldown) || !p.lastProbeAt.CompareAndSwap(last, &now) {
		return
	}
	for _, conn := range p.conns {
		conn.ResetConnectBackoff()
		conn.Connect()
	}
	probeConn := p.conns[0]
	if probeConn.GetState() != connectivity.TransientFailure {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	probeConn.WaitForStateChange(waitCtx, connectivity.TransientFailure)
}

func (p *grpcConnPool) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	return p.pickRoundRobin().Invoke(ctx, method, args, reply, opts...)
}

func (p *grpcConnPool) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return p.pickRoundRobin().NewStream(ctx, desc, method, opts...)
}

type grpcPooledClient struct {
	pb.WeaviateClient
	pool      *grpcConnPool
	bulkPool  *grpcConnPool
	breakers  circuitBreakers
	authMD    metadata.MD
	closeOnce sync.Once
}

func (c *grpcPooledClient) requestPool(ctx context.Context, method string) *grpcConnPool {
	if method != pb.Weaviate_Search_FullMethodName || workqueue.Class(ctx) == workqueue.Bulk {
		return c.bulkPool
	}
	return c.pool
}

func (c *grpcPooledClient) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	return c.requestPool(ctx, method).Invoke(ctx, method, args, reply, opts...)
}

func (c *grpcPooledClient) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.requestPool(ctx, method).NewStream(ctx, desc, method, opts...)
}

func (c *grpcPooledClient) close() {
	c.closeOnce.Do(func() {
		for _, pool := range []*grpcConnPool{c.pool, c.bulkPool} {
			for _, conn := range pool.conns {
				_ = conn.Close()
			}
		}
	})
}

func NewWithTLS(endpoint string, settings outbound.TLS, apiKey ...string) (*Store, error) {
	store, _, err := NewWithTransport(endpoint, "", settings, apiKey...)
	return store, err
}

// NewWithTransport uses the HTTP endpoint scheme to select TLS for both
// protocols. The caller owns the returned cleanup function.
func NewWithTransport(endpoint, grpcAddress string, settings outbound.TLS, apiKey ...string) (*Store, func(), error) {
	return NewWithGRPCOptions(endpoint, grpcAddress, settings, GRPCOptions{}, apiKey...)
}

// NewWithGRPCOptions is NewWithTransport with tuned gRPC client options.
func NewWithGRPCOptions(endpoint, grpcAddress string, settings outbound.TLS, options GRPCOptions, apiKey ...string) (*Store, func(), error) {
	size, err := options.poolSize()
	if err != nil {
		return nil, nil, err
	}
	config, err := settings.ForURL(endpoint)
	if err != nil {
		return nil, nil, fmt.Errorf("weaviate TLS: %w", err)
	}
	store := newStore(endpoint, outbound.Transport(config), apiKey)
	store.Client.CheckRedirect = outbound.CheckRedirect
	if grpcAddress == "" {
		return store, store.Close, nil
	}
	host, port, err := net.SplitHostPort(grpcAddress)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || strings.ContainsAny(host, "/?#@ \\%\t\n\r") || portErr != nil || portNumber == 0 {
		return nil, nil, ErrGRPCAddress
	}
	target := "dns:///" + grpcAddress
	readPool, err := newGRPCConnPool(target, config, size)
	if err != nil {
		return nil, nil, err
	}
	bulkPool, err := newGRPCConnPool(target, config, size)
	if err != nil {
		for _, conn := range readPool.conns {
			_ = conn.Close()
		}
		return nil, nil, err
	}
	client := &grpcPooledClient{pool: readPool, bulkPool: bulkPool}
	if store.apiKey != "" {
		client.authMD = metadata.Pairs("authorization", "Bearer "+store.apiKey)
	}
	client.WeaviateClient = pb.NewWeaviateClient(client)
	store.grpc = client
	return store, func() { store.Close(); client.close() }, nil
}

func newGRPCConnPool(target string, config *tls.Config, size int) (*grpcConnPool, error) {
	conns := make([]*grpc.ClientConn, 0, size)
	for range size {
		transport := insecure.NewCredentials()
		if config != nil {
			transport = credentials.NewTLS(config.Clone())
		}
		conn, dialErr := grpc.NewClient(
			target,
			grpc.WithTransportCredentials(transport),
			grpc.WithDefaultServiceConfig(grpcServiceConfig),
			grpc.WithChainUnaryInterceptor(integrationUnary),
			grpc.WithChainStreamInterceptor(integrationStream),
			grpc.WithInitialWindowSize(grpcInitialWindowSize),
			grpc.WithInitialConnWindowSize(grpcInitialConnWindowSize),
			grpc.WithConnectParams(grpc.ConnectParams{
				Backoff: backoff.Config{
					BaseDelay:  100 * time.Millisecond,
					Multiplier: 1.6,
					Jitter:     0.2,
					MaxDelay:   5 * time.Second,
				},
				MinConnectTimeout: 2 * time.Second,
			}),
			grpc.WithKeepaliveParams(keepalive.ClientParameters{
				Time:                grpcKeepaliveTime,
				Timeout:             grpcKeepaliveTimeout,
				PermitWithoutStream: false,
			}),
		)
		if dialErr != nil {
			for _, openConn := range conns {
				_ = openConn.Close()
			}
			return nil, ErrGRPCAddress
		}
		conn.Connect()
		conns = append(conns, conn)
	}
	return &grpcConnPool{conns: conns}, nil
}
