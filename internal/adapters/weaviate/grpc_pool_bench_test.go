package weaviate_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

type grpcBenchServer struct {
	pb.UnimplementedWeaviateServer
	reply        *pb.SearchReply
	grouped      *pb.SearchReply
	calls        atomic.Int64
	groupedCalls atomic.Int64
	wave         atomic.Pointer[groupedSearchWave]
}

// Hold each grouped response until all concurrent searches have reached
// the server. Benchmarks leave the wave unset and measure normal replies.
type groupedSearchWave struct {
	size  int64
	ready chan struct{}
}

func newGRPCBenchServer(rows int) *grpcBenchServer {
	passage := strings.Repeat("passage text ", 80) // ~1040 bytes
	results := make([]*pb.SearchResult, rows)
	for i := range rows {
		results[i] = &pb.SearchResult{
			Properties: &pb.PropertiesResult{
				NonRefProps: &pb.Properties{
					Fields: map[string]*pb.Value{
						"segmentId":    {Kind: &pb.Value_TextValue{TextValue: fmt.Sprintf("seg-%d", i)}},
						"generationId": {Kind: &pb.Value_TextValue{TextValue: "generation"}},
						"versionId":    {Kind: &pb.Value_TextValue{TextValue: fmt.Sprintf("ver-%d", i)}},
						"passageText":  {Kind: &pb.Value_TextValue{TextValue: passage}},
					},
				},
			},
			Metadata: &pb.MetadataResult{
				Score:           0.5,
				ScorePresent:    true,
				Distance:        float32(i) / float32(rows),
				DistancePresent: true,
			},
		}
	}
	reply := &pb.SearchReply{Results: results}
	// Pre-populate protobuf cached size before concurrent marshaling.
	_, _ = proto.Marshal(reply)
	groups := make([]*pb.GroupByResult, rows)
	for i, result := range results {
		groups[i] = &pb.GroupByResult{
			Name:    result.GetProperties().GetNonRefProps().GetFields()["versionId"].GetTextValue(),
			Objects: []*pb.SearchResult{result},
		}
	}
	grouped := &pb.SearchReply{GroupByResults: groups}
	_, _ = proto.Marshal(grouped)
	return &grpcBenchServer{reply: reply, grouped: grouped}
}

func (s *grpcBenchServer) Search(ctx context.Context, req *pb.SearchRequest) (*pb.SearchReply, error) {
	s.calls.Add(1)
	if group := req.GetGroupBy(); group != nil {
		count := s.groupedCalls.Add(1)
		if wave := s.wave.Load(); wave != nil {
			if count == wave.size {
				close(wave.ready)
			}
			select {
			case <-wave.ready:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if !slices.Equal(group.GetPath(), []string{"versionId"}) || group.GetObjectsPerGroup() != 2 {
			return nil, fmt.Errorf("unexpected grouping %v", group)
		}
		return s.grouped, nil
	}
	return s.reply, nil
}

type grpcBenchHarness struct {
	store  *weaviate.Store
	fake   *grpcBenchServer
	routes []retrieval.Route
	scope  corpus.Scope
	req    retrieval.Request
}

func newGRPCBenchHarness(tb testing.TB, rows int) *grpcBenchHarness {
	tb.Helper()

	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	tb.Cleanup(httpServer.Close)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	fake := newGRPCBenchServer(rows)
	grpcServer := grpc.NewServer()
	pb.RegisterWeaviateServer(grpcServer, fake)
	go func() { _ = grpcServer.Serve(listener) }()
	tb.Cleanup(grpcServer.Stop)

	store, closeStore, err := weaviate.NewWithTransport(httpServer.URL, listener.Addr().String(), outbound.TLS{}, "bench-api-key")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(closeStore)

	gen := content.Generation{
		ID:                    "generation",
		Collection:            "ItemSearch",
		ItemKeywordsProjected: true,
		Fields: []corpus.Field{
			{Name: "title", PartRole: "title", Type: "string", Roles: []string{"search"}},
			{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Analyzer: "folded"},
		},
	}
	routes := []retrieval.Route{{CorpusID: "corpus", Generation: gen}}
	scope := corpus.Scope{Organization: "organization"}
	req := retrieval.Request{
		Query:   "harbour authority",
		Mode:    "hybrid",
		Vector:  make([]float32, 768),
		GroupBy: "record",
		K:       rows,
	}

	// Warm up schema caches and establish gRPC connection(s).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hits, err := store.Search(ctx, routes, scope, req)
	if err != nil {
		tb.Fatalf("warmup search failed: %v", err)
	}
	if len(hits) != rows {
		tb.Fatalf("warmup hits = %d, want %d", len(hits), rows)
	}
	fake.calls.Store(0)
	fake.groupedCalls.Store(0)

	return &grpcBenchHarness{
		store:  store,
		fake:   fake,
		routes: routes,
		scope:  scope,
		req:    req,
	}
}

func percentileDuration(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func (s *grpcBenchServer) checkCalls(tb testing.TB, searches int) {
	tb.Helper()
	if got := s.groupedCalls.Load(); got != int64(searches) {
		tb.Fatalf("%d searches made %d grouped gRPC calls, want one per search", searches, got)
	}
	// Two keyword copies and one grouped dense search cover every item.
	if got, want := s.calls.Load(), int64(searches)*3; got != want {
		tb.Fatalf("%d searches made %d gRPC calls, want %d", searches, got, want)
	}
}

// Exercise a shared pool under concurrent searches, then reuse it.
// Latency distributions and allocations belong to BenchmarkGRPCPool.
func TestConcurrentGRPCSearchCalls(t *testing.T) {
	const rows = 150
	h := newGRPCBenchHarness(t, rows)
	for _, workers := range []int{1, 8, 32} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for round := range 2 {
				h.fake.calls.Store(0)
				h.fake.groupedCalls.Store(0)
				h.fake.wave.Store(&groupedSearchWave{size: int64(workers), ready: make(chan struct{})})
				group, work := errgroup.WithContext(ctx)
				for range workers {
					group.Go(func() error {
						hits, err := h.store.Search(work, h.routes, h.scope, h.req)
						if err != nil {
							return err
						}
						if len(hits) != rows {
							return fmt.Errorf("got %d hits, want %d", len(hits), rows)
						}
						return nil
					})
				}
				if err := group.Wait(); err != nil {
					t.Fatalf("wave %d with %d of %d grouped calls: %v", round, h.fake.groupedCalls.Load(), workers, err)
				}
				h.fake.checkCalls(t, workers)
			}
		})
	}
}

func BenchmarkGRPCPool(b *testing.B) {
	const rows = 150
	for _, conc := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("rows=%d/conc=%d", rows, conc), func(b *testing.B) {
			h := newGRPCBenchHarness(b, rows)
			latencies := make([]time.Duration, b.N)
			group, ctx := errgroup.WithContext(b.Context())
			b.ReportAllocs()
			b.ResetTimer()
			start := time.Now()
			for worker := range min(conc, b.N) {
				group.Go(func() error {
					for i := worker; i < b.N; i += conc {
						t0 := time.Now()
						_, err := h.store.Search(ctx, h.routes, h.scope, h.req)
						latencies[i] = time.Since(t0)
						if err != nil {
							return err
						}
					}
					return nil
				})
			}
			err := group.Wait()
			elapsed := time.Since(start)
			b.StopTimer()
			if err != nil {
				b.Fatalf("search failed: %v", err)
			}
			h.fake.checkCalls(b, b.N)
			slices.Sort(latencies)
			b.ReportMetric(float64(percentileDuration(latencies, 0.50).Microseconds())/1000.0, "p50-ms")
			b.ReportMetric(float64(percentileDuration(latencies, 0.95).Microseconds())/1000.0, "p95-ms")
			b.ReportMetric(float64(percentileDuration(latencies, 0.99).Microseconds())/1000.0, "p99-ms")
			b.ReportMetric(float64(b.N)/elapsed.Seconds(), "search/s")
		})
	}
}
