package weaviate

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
)

func TestCircuitBreakerStateMachine(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	b := newCircuitBreaker(3, 100*time.Millisecond, clock)

	// Two failures followed by a success resets the streak.
	for range 2 {
		ok, probe := b.Allow()
		if !ok || probe {
			t.Fatalf("closed Allow = (%v, %v), want (true, false)", ok, probe)
		}
		b.RecordFailure(probe)
	}
	b.RecordSuccess(false)
	if b.State() != breakerClosed {
		t.Fatalf("state after reset = %v, want closed", b.State())
	}

	// Three consecutive failures open the breaker.
	for range 3 {
		ok, probe := b.Allow()
		if !ok || probe {
			t.Fatalf("closed Allow = (%v, %v), want (true, false)", ok, probe)
		}
		b.RecordFailure(probe)
	}
	if b.State() != breakerOpen {
		t.Fatalf("state after threshold failures = %v, want open", b.State())
	}

	// Calls before cooldown are rejected; stale non-probe success cannot close it.
	if ok, _ := b.Allow(); ok {
		t.Fatal("Allow succeeded while open before cooldown")
	}
	b.RecordSuccess(false)
	if b.State() != breakerOpen {
		t.Fatalf("stale non-probe success changed open state to %v", b.State())
	}

	// Advance past cooldown -> half-open admits exactly one probe.
	advance(100 * time.Millisecond)
	ok, probe := b.Allow()
	if !ok || !probe {
		t.Fatalf("first half-open Allow = (%v, %v), want (true, true)", ok, probe)
	}
	if b.State() != breakerHalfOpen {
		t.Fatalf("state = %v, want half-open", b.State())
	}
	if ok2, probe2 := b.Allow(); ok2 || probe2 {
		t.Fatalf("concurrent half-open Allow = (%v, %v), want (false, false)", ok2, probe2)
	}

	// Neutral release frees the probe slot without closing.
	b.ReleaseProbe(probe)
	ok, probe = b.Allow()
	if !ok || !probe {
		t.Fatalf("re-acquired half-open Allow = (%v, %v), want (true, true)", ok, probe)
	}

	// Failed probe re-opens and restarts cooldown.
	b.RecordFailure(probe)
	if b.State() != breakerOpen {
		t.Fatalf("state after failed probe = %v, want open", b.State())
	}
	advance(50 * time.Millisecond)
	if ok, _ := b.Allow(); ok {
		t.Fatal("Allow succeeded before restarted cooldown elapsed")
	}

	// After second cooldown, a single healthy probe closes the breaker.
	advance(60 * time.Millisecond)
	ok, probe = b.Allow()
	if !ok || !probe {
		t.Fatalf("probe after second cooldown = (%v, %v), want (true, true)", ok, probe)
	}
	b.RecordSuccess(probe)
	if b.State() != breakerClosed || !b.fastClosed.Load() {
		t.Fatalf("state=%v fastClosed=%v, want closed+fastClosed", b.State(), b.fastClosed.Load())
	}
}

func TestScopedBreakerCachePreservesFailureState(t *testing.T) {
	const capacity = 2048
	var breakers circuitBreakers
	scope := func(i int) breakerScope { return breakerScope{tenant: strconv.Itoa(i)} }
	open := breakers.forScope(scope(0))
	open.now = func() time.Time { return time.Time{} }
	for range defaultBreakerThreshold {
		open.RecordFailure(false)
	}
	var now time.Time
	halfOpen := breakers.forScope(scope(1))
	halfOpen.now = func() time.Time { return now }
	for range defaultBreakerThreshold {
		halfOpen.RecordFailure(false)
	}
	now = now.Add(defaultBreakerCooldown)
	if allowed, probe := halfOpen.Allow(); !allowed || !probe {
		t.Fatal("expected an in-flight half-open probe")
	}
	for i := 2; i <= capacity; i++ {
		breakers.forScope(scope(i)).RecordFailure(false)
	}

	for i := 0; i <= 1; i++ {
		if allowed, _ := breakers.forScope(scope(i)).Allow(); allowed {
			t.Errorf("scope %d admitted a request after cache growth", i)
		}
	}
	for i := 2; i <= capacity; i++ {
		breaker := breakers.forScope(scope(i))
		for range defaultBreakerThreshold - 1 {
			breaker.RecordFailure(false)
		}
		if allowed, _ := breaker.Allow(); allowed {
			t.Fatalf("scope %d lost its failure streak after cache growth", i)
		}
	}
}

type controllableGRPCServer struct {
	pb.UnimplementedWeaviateServer
	hits          atomic.Int64
	entered       chan struct{}
	release       chan struct{}
	timeoutTenant string
}

func (s *controllableGRPCServer) Search(ctx context.Context, req *pb.SearchRequest) (*pb.SearchReply, error) {
	s.hits.Add(1)
	if s.timeoutTenant != "" && req.GetTenant() == s.timeoutTenant {
		return nil, status.Error(codes.DeadlineExceeded, "injected tenant timeout")
	}
	for _, field := range []string{displayPayload, compactDisplayProperty} {
		if slices.Contains(req.GetProperties().GetNonRefProperties(), field) {
			return nil, status.Error(codes.Unknown, "no such prop with name '"+field+"'")
		}
	}
	if s.entered != nil {
		select {
		case s.entered <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &pb.SearchReply{Results: []*pb.SearchResult{{
		Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: map[string]*pb.Value{
			"segmentId":    {Kind: &pb.Value_TextValue{TextValue: "seg-1"}},
			"generationId": {Kind: &pb.Value_TextValue{TextValue: "gen-1"}},
		}}},
		Metadata: &pb.MetadataResult{ScorePresent: true, Score: 1.0},
	}}}, nil
}

func TestGRPCBreakerIsolatesTenantAndOperation(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rpc := grpc.NewServer()
	pb.RegisterWeaviateServer(rpc, &controllableGRPCServer{timeoutTenant: "slow-tenant"})
	go func() { _ = rpc.Serve(lis) }()
	t.Cleanup(rpc.Stop)
	store, closeStore, err := NewWithTransport("http://weaviate.test", lis.Addr().String(), outbound.TLS{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStore)
	request := func(tenant, operation string) error {
		ctx := context.WithValue(t.Context(), tenantKey{}, tenant)
		_, err := store.grpcSearch(ctx, &pb.SearchRequest{Collection: InitialCollection}, operation, 2<<20, false)
		return err
	}
	for range defaultBreakerThreshold {
		if err := request("slow-tenant", telemetry.OpQuery); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("slow query = %v, want timeout", err)
		}
	}
	if err := request("slow-tenant", telemetry.OpQuery); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("slow query = %v, want open circuit", err)
	}
	if err := request("slow-tenant", telemetry.OpRead); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow tenant read = %v, want a new RPC and its timeout", err)
	}
	if err := request("healthy-tenant", telemetry.OpQuery); err != nil {
		t.Fatalf("healthy tenant query = %v, want success", err)
	}
}

func TestGRPCBreaker(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	srv1 := grpc.NewServer()
	initialServer := &controllableGRPCServer{}
	pb.RegisterWeaviateServer(srv1, initialServer)
	go func() { _ = srv1.Serve(lis) }()
	t.Cleanup(srv1.Stop)

	store, closeStore, err := NewWithTransport("http://weaviate.test", addr, outbound.TLS{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStore)

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	const cooldown = 5 * time.Second
	for _, field := range []string{displayPayload, compactDisplayProperty} {
		t.Run(field, func(t *testing.T) {
			breaker := store.grpcBreaker(t.Context(), "Example", telemetry.OpRead)
			breaker.threshold, breaker.now = 1, clock
			if _, err := store.searchRows(t.Context(), "Example", searchBranch{}, filter{}, searchOrder{}, 1, true, false, field); !errors.Is(err, errDisplayUnavailable) || breaker.State() != breakerClosed {
				t.Fatalf("missing %s returned %v with breaker state %v, want errDisplayUnavailable and a closed breaker", field, err, breaker.State())
			}
			store.noteDisplaySchema("Example", field == displayPayload, field == compactDisplayProperty)
			for _, wantCalls := range []int64{2, 1} {
				before := initialServer.hits.Load()
				rows, err := store.searchRankedPassages(t.Context(), "Example", searchBranch{}, filter{}, 1)
				if err != nil || len(rows) != 1 || rows[0].SegmentID != "seg-1" {
					t.Fatalf("required-field search returned %+v: %v", rows, err)
				}
				if calls := initialServer.hits.Load() - before; calls != wantCalls || breaker.State() != breakerClosed {
					t.Fatalf("required-field search used %d RPCs with breaker state %v, want %d RPCs and a closed breaker", calls, breaker.State(), wantCalls)
				}
			}
		})
	}
	breaker := store.grpcBreaker(t.Context(), "Example", telemetry.OpQuery)
	breaker.now = clock

	routes := []retrieval.Route{{CorpusID: "corpus", Generation: content.Generation{ID: "gen-1", Collection: "Example"}}}
	scope := corpus.Scope{Organization: "org"}
	req := retrieval.Request{Mode: "lexical", Query: "harbour"}

	// Healthy search succeeds.
	if hits, err := store.Search(context.Background(), routes, scope, req); err != nil || len(hits) != 1 {
		t.Fatalf("initial healthy search = %v, %v", hits, err)
	}

	// Stop server and drive consecutive failures to open the breaker.
	srv1.Stop()
	for i := range 5 {
		_, err := store.Search(context.Background(), routes, scope, req)
		if !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("failure %d err = %v, want retrieval.ErrUnavailable", i+1, err)
		}
	}
	if breaker.State() != breakerOpen {
		t.Fatalf("breaker state = %v, want open", breaker.State())
	}

	// Already-canceled and expired callers keep context error identity even when
	// the circuit is open.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Search(canceledCtx, routes, scope, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("open breaker with canceled ctx err = %v, want context.Canceled", err)
	}
	expiredCtx, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expire()
	if _, err := store.Search(expiredCtx, routes, scope, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("open breaker with expired ctx err = %v, want context.DeadlineExceeded", err)
	}

	// 200 searches after breaker opens must fast-fail with p99 <= 20 ms.
	// With the injected clock held constant, cooldown cannot expire mid-sample.
	const fastFailCount = 200
	latencies := make([]time.Duration, fastFailCount)
	for i := range fastFailCount {
		t0 := time.Now()
		_, err := store.Search(context.Background(), routes, scope, req)
		latencies[i] = time.Since(t0)
		if !errors.Is(err, ErrCircuitOpen) || !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("fast-fail %d err = %v, want ErrCircuitOpen/ErrUnavailable", i, err)
		}
	}
	slices.Sort(latencies)
	p99 := latencies[int(float64(len(latencies)-1)*0.99)]
	t.Logf("breaker open fast-fail (n=%d): p50=%s p99=%s", fastFailCount, latencies[len(latencies)/2], p99)
	if p99 > 20*time.Millisecond {
		t.Fatalf("breaker fast-fail p99 = %s, want <= 20ms", p99)
	}

	restartCtx, cancelRestart := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelRestart()
	conns := store.grpcPooled().pool.conns
	// Observe the outage before rebinding so readiness must come from srv2.
	for _, conn := range conns {
		conn.Connect()
	}
	awaitGRPCPoolState(t, restartCtx, conns, connectivity.TransientFailure)

	// Restart a healthy server on the same address with a probe gate to verify
	// half-open admits exactly one probe.
	lis2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("re-listen %s: %v", addr, err)
	}
	probeGate := &controllableGRPCServer{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	srv2 := grpc.NewServer()
	pb.RegisterWeaviateServer(srv2, probeGate)
	go func() { _ = srv2.Serve(lis2) }()
	t.Cleanup(srv2.Stop)

	// The search can use any read-pool connection.
	awaitGRPCPoolState(t, restartCtx, conns, connectivity.Ready)

	// Advance fake clock past cooldown without sleeping.
	advance(cooldown + time.Millisecond)

	// Launch the single half-open probe and wait until it reaches the server.
	probeDone := make(chan error, 1)
	go func() {
		_, err := store.Search(t.Context(), routes, scope, req)
		probeDone <- err
	}()
	select {
	case <-probeGate.entered:
	case err := <-probeDone:
		t.Fatalf("half-open probe finished while waiting for server entry: %v", err)
	case <-restartCtx.Done():
		t.Fatalf("half-open probe did not reach restarted server: %v", restartCtx.Err())
	}

	// While the single probe is in-flight, concurrent callers must be rejected.
	const concurrentDuringProbe = 16
	var rejected atomic.Int32
	var wg sync.WaitGroup
	wg.Add(concurrentDuringProbe)
	for range concurrentDuringProbe {
		go func() {
			defer wg.Done()
			_, err := store.Search(context.Background(), routes, scope, req)
			if errors.Is(err, ErrCircuitOpen) {
				rejected.Add(1)
			}
		}()
	}
	wg.Wait()
	if rejected.Load() != concurrentDuringProbe {
		t.Fatalf("half-open rejected %d/%d concurrent callers, want all rejected", rejected.Load(), concurrentDuringProbe)
	}
	if got := probeGate.hits.Load(); got != 1 {
		t.Fatalf("half-open admitted %d probes to server, want exactly 1", got)
	}

	// Release the single healthy probe -> circuit closes immediately.
	close(probeGate.release)
	if err := <-probeDone; err != nil {
		t.Fatalf("half-open probe failed: %v", err)
	}
	if breaker.State() != breakerClosed {
		t.Fatalf("breaker state after healthy probe = %v, want closed", breaker.State())
	}

	// Subsequent searches succeed normally.
	for i := range 10 {
		hits, err := store.Search(context.Background(), routes, scope, req)
		if err != nil || len(hits) != 1 {
			t.Fatalf("post-recovery search %d = %v, %v", i, hits, err)
		}
	}
}

func awaitGRPCPoolState(t *testing.T, ctx context.Context, conns []*grpc.ClientConn, want connectivity.State) {
	t.Helper()
	for i, conn := range conns {
		for state := conn.GetState(); state != want; state = conn.GetState() {
			if !conn.WaitForStateChange(ctx, state) {
				t.Fatalf("read pool connection %d state = %s, want %s: %v", i, conn.GetState(), want, ctx.Err())
			}
		}
	}
}

type panickingWeaviateClient struct {
	pb.WeaviateClient
}

func (panickingWeaviateClient) Search(context.Context, *pb.SearchRequest, ...grpc.CallOption) (*pb.SearchReply, error) {
	panic("simulated grpc client panic")
}

// malformedRowWeaviateClient returns a SearchReply whose protobuf Value carries
// a typed-nil *pb.Value_TextValue oneof wrapper so decoding the row panics
// inside grpcSearchRows without any production test hook.
type malformedRowWeaviateClient struct {
	pb.WeaviateClient
}

func (malformedRowWeaviateClient) Search(context.Context, *pb.SearchRequest, ...grpc.CallOption) (*pb.SearchReply, error) {
	return &pb.SearchReply{Results: []*pb.SearchResult{{
		Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: map[string]*pb.Value{
			"segmentId": {Kind: (*pb.Value_TextValue)(nil)},
		}}},
	}}}, nil
}

func TestGRPCDecodePanicRecoveredToErrUnavailable(t *testing.T) {
	store := New("http://weaviate.test")

	routes := []retrieval.Route{{CorpusID: "corpus", Generation: content.Generation{ID: "gen-1", Collection: "Example"}}}
	scope := corpus.Scope{Organization: "org"}
	req := retrieval.Request{Mode: "lexical", Query: "harbour"}

	// 1. Panic inside result decode path recovers to retrieval.ErrUnavailable.
	store.grpc = malformedRowWeaviateClient{}
	_, err := store.Search(context.Background(), routes, scope, req)
	if !errors.Is(err, retrieval.ErrUnavailable) || !strings.Contains(err.Error(), "projection decode panic") {
		t.Fatalf("decode panic err = %v, want projection decode panic wrapping retrieval.ErrUnavailable", err)
	}

	// 2. Panic inside grpc client Search recovers to retrieval.ErrUnavailable.
	store.grpc = panickingWeaviateClient{}
	_, err = store.Search(context.Background(), routes, scope, req)
	if !errors.Is(err, retrieval.ErrUnavailable) || !strings.Contains(err.Error(), "projection query panic") {
		t.Fatalf("client panic err = %v, want projection query panic wrapping retrieval.ErrUnavailable", err)
	}
}

func TestGRPCPoolSkipsUnavailableConnections(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pb.RegisterWeaviateServer(srv, &controllableGRPCServer{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	store, closeStore, err := NewWithTransport("http://weaviate.test", lis.Addr().String(), outbound.TLS{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStore)

	pool := store.grpcPooled().pool
	// Close every connection but the last (Shutdown state), leaving one usable.
	last := len(pool.conns) - 1
	for i := range last {
		_ = pool.conns[i].Close()
	}
	for i := range 3 * len(pool.conns) {
		if got := pool.pickRoundRobin(); got != pool.conns[last] {
			t.Fatalf("pick %d returned unavailable conn %p, want healthy conn %p", i, got, pool.conns[last])
		}
	}
	// When no connection is usable, pick falls back to round-robin without panicking.
	_ = pool.conns[last].Close()
	if got := pool.pickRoundRobin(); got == nil {
		t.Fatal("fallback pick returned nil")
	}
}
