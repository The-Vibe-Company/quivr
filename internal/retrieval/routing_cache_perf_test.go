package retrieval

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// routingCachePerfStore is a separate-read Routing whose Corpora can be
// archived or cut over, and which counts its reads. gate, when set, holds
// every Authorize until it is closed.
type routingCachePerfStore struct {
	mu         sync.Mutex
	archived   bool
	generation string
	authorizes atomic.Int64
	reads      atomic.Int64
	gate       chan struct{}
	delay      time.Duration
}

func (s *routingCachePerfStore) Authorize(ctx context.Context, _ corpus.Scope, _ []string) error {
	s.authorizes.Add(1)
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.archived {
		return corpus.ErrArchived
	}
	return nil
}

func (s *routingCachePerfStore) Generation(_ context.Context, _, corpusID string) (content.Generation, error) {
	s.reads.Add(1)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return content.Generation{ID: s.generation + "/" + corpusID, ProfileVersion: ProfileVersion}, nil
}

func (s *routingCachePerfStore) set(archived bool, generation string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.archived, s.generation = archived, generation
}

// routingCachePerfBatch is the same store behind one combined read.
type routingCachePerfBatch struct{ *routingCachePerfStore }

// AuthorizeAndRoute spends one simulated round trip, like the PostgreSQL store.
func (b routingCachePerfBatch) AuthorizeAndRoute(ctx context.Context, _ corpus.Scope, ids []string) ([]content.Generation, []error, error) {
	b.authorizes.Add(1)
	b.reads.Add(int64(len(ids)))
	if b.gate != nil {
		select {
		case <-b.gate:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	if b.delay > 0 {
		time.Sleep(b.delay)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.archived {
		return nil, nil, corpus.ErrArchived
	}
	gens, errs := make([]content.Generation, len(ids)), make([]error, len(ids))
	for i, id := range ids {
		gens[i] = content.Generation{ID: b.generation + "/" + id, ProfileVersion: ProfileVersion}
	}
	return gens, errs, nil
}

func routingCachePerfScope() corpus.Scope {
	return corpus.Scope{Organization: "org", Corpora: []string{"a", "b"}}
}

func routingCachePerfRoute(t testing.TB, s Service) ([]content.Generation, error) {
	t.Helper()
	gens, errs, _, _, err := s.authorizeAndRoute(context.Background(), routingCachePerfScope(), Request{CorpusIDs: []string{"a", "b"}})
	if err != nil {
		return nil, err
	}
	for _, e := range errs {
		if e != nil {
			return nil, e
		}
	}
	return gens, nil
}

// Without a RoutingCache every search reads routing, so an archive and a
// cutover are seen by the very next search.
func TestRoutingCacheUnsetSeesArchiveAndCutoverAtOnce(t *testing.T) {
	store := &routingCachePerfStore{generation: "g1"}
	for name, routing := range map[string]Routing{"separate": store, "batch": routingCachePerfBatch{store}} {
		t.Run(name, func(t *testing.T) {
			store.set(false, "g1")
			s := Service{Routing: routing}
			if _, err := routingCachePerfRoute(t, s); err != nil {
				t.Fatal(err)
			}
			store.set(false, "g2")
			gens, err := routingCachePerfRoute(t, s)
			if err != nil || gens[0].ID != "g2/a" {
				t.Fatalf("cutover not seen: %v %v", gens, err)
			}
			store.set(true, "g2")
			if _, err := routingCachePerfRoute(t, s); !errors.Is(err, corpus.ErrArchived) {
				t.Fatalf("archive not seen: %v", err)
			}
		})
	}
}

// A fresh answer is served without reading the store, until it expires or
// the cache is invalidated; refusals are never kept.
func TestRoutingCacheKeepsSuccessForTTL(t *testing.T) {
	for _, batch := range []bool{false, true} {
		store := &routingCachePerfStore{generation: "g1"}
		var routing Routing = store
		if batch {
			routing = routingCachePerfBatch{store}
		}
		now := time.Unix(1000, 0)
		cache := &RoutingCache{TTL: 2 * time.Second, now: func() time.Time { return now }}
		s := Service{Routing: routing, RoutingCache: cache}

		gens, err := routingCachePerfRoute(t, s)
		if err != nil || len(gens) != 2 || gens[1].ID != "g1/b" {
			t.Fatalf("batch=%v: %v %v", batch, gens, err)
		}
		store.set(false, "g2")
		gens, err = routingCachePerfRoute(t, s)
		if err != nil || gens[0].ID != "g1/a" || store.authorizes.Load() != 1 || store.reads.Load() != 2 {
			t.Fatalf("batch=%v: hit read the store: %v %v auth=%d reads=%d", batch, gens, err, store.authorizes.Load(), store.reads.Load())
		}
		// A caller's change to its answer never reaches the next search.
		gens[0].ID = "mutated"

		now = now.Add(2 * time.Second)
		if gens, err = routingCachePerfRoute(t, s); err != nil || gens[0].ID != "g2/a" {
			t.Fatalf("batch=%v: expired entry served: %v %v", batch, gens, err)
		}

		store.set(true, "g2")
		cache.Invalidate()
		for range 2 {
			if _, err = routingCachePerfRoute(t, s); !errors.Is(err, corpus.ErrArchived) {
				t.Fatalf("batch=%v: archive after Invalidate: %v", batch, err)
			}
		}
		if got := store.authorizes.Load(); got != 4 {
			t.Fatalf("batch=%v: refusal was kept: %d authorizations", batch, got)
		}
	}
}

// Concurrent identical misses share one read; a caller leaving early does
// not fail the others.
func TestRoutingCacheCoalescesConcurrentMisses(t *testing.T) {
	store := &routingCachePerfStore{generation: "g1", gate: make(chan struct{})}
	cache := &RoutingCache{TTL: time.Minute}
	s := Service{Routing: store, RoutingCache: cache}
	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := range callers {
		wg.Go(func() { _, errs[i] = routingCachePerfRoute(t, s) })
	}
	leaving, leave := context.WithCancel(context.Background())
	left := make(chan error, 1)
	go func() {
		_, _, _, _, err := s.authorizeAndRoute(leaving, routingCachePerfScope(), Request{CorpusIDs: []string{"a", "b"}})
		left <- err
	}()
	routingCachePerfAwaitWaiters(t, cache, callers+1)
	leave()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Fatalf("leaving caller: %v", err)
	}
	close(store.gate)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := store.authorizes.Load(); got != 1 {
		t.Fatalf("authorizations = %d, want 1", got)
	}
}

// An answer read before Invalidate is never kept after it.
func TestRoutingCacheInvalidateDropsInflightAnswer(t *testing.T) {
	store := &routingCachePerfStore{generation: "g1", gate: make(chan struct{})}
	cache := &RoutingCache{TTL: time.Minute}
	s := Service{Routing: store, RoutingCache: cache}
	done := make(chan error, 1)
	go func() { _, err := routingCachePerfRoute(t, s); done <- err }()
	routingCachePerfAwaitWaiters(t, cache, 1)
	cache.Invalidate()
	close(store.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	store.set(true, "g1")
	if _, err := routingCachePerfRoute(t, s); !errors.Is(err, corpus.ErrArchived) {
		t.Fatalf("stale answer kept across Invalidate: %v", err)
	}
}

func routingCachePerfAwaitWaiters(t *testing.T, c *RoutingCache, want int) {
	t.Helper()
	for {
		c.mu.Lock()
		got := 0
		for _, call := range c.inflight {
			got += call.waiters
		}
		c.mu.Unlock()
		if got == want {
			return
		}
		runtime.Gosched()
	}
}

// BenchmarkRoutingCache pairs canonical routing per search with a kept one,
// over a store with a simulated 1 ms round trip per read.
func BenchmarkRoutingCache(b *testing.B) {
	for _, tc := range []struct {
		name  string
		cache *RoutingCache
	}{{"canonical", nil}, {"cached", &RoutingCache{TTL: 2 * time.Second}}} {
		b.Run(tc.name, func(b *testing.B) {
			store := &routingCachePerfStore{generation: "g1", delay: time.Millisecond}
			s := Service{Routing: routingCachePerfBatch{store}, RoutingCache: tc.cache}
			b.ResetTimer()
			for b.Loop() {
				if _, err := routingCachePerfRoute(b, s); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(store.authorizes.Load())/float64(b.N), "store_reads/op")
		})
	}
}
