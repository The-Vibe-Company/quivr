package retrieval

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// countingRegistry routes the Corpus to generation and counts its reads.
type countingRegistry struct {
	generation, space string
	reads             int
	routing           *content.IngestionRouting
}

func (r *countingRegistry) VectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, int64, error) {
	r.reads++
	return content.Generation{ID: r.generation, SpaceID: r.space, IngestionRouting: r.routing}, []content.SpaceCoverage{{GenerationRole: content.SpaceServed, Segments: int64(r.reads)}}, 10, nil
}

// Coverage is counted once per TTL and routed generation and space, not per
// search.
func TestCoverageIsReadOncePerTTLAndGeneration(t *testing.T) {
	now := time.Unix(0, 0)
	cache := &CoverageCache{TTL: 10 * time.Second, now: func() time.Time { return now }}
	registry := &countingRegistry{generation: "gen-a", space: "small@1"}
	route := Route{CorpusID: "corpus", Generation: content.Generation{ID: "gen-a", SpaceID: "small@1"}}
	read := func() int64 {
		t.Helper()
		spaces, _, err := cache.spaces(context.Background(), registry, "org", route)
		if err != nil {
			t.Fatal(err)
		}
		return spaces[0].Segments
	}
	read()
	now = now.Add(9 * time.Second)
	if read(); registry.reads != 1 {
		t.Fatalf("%d registry reads within the TTL, want 1", registry.reads)
	}
	now = now.Add(2 * time.Second)
	if read(); registry.reads != 2 {
		t.Fatalf("%d registry reads after the TTL, want 2", registry.reads)
	}
	registry.generation, route.Generation.ID = "gen-b", "gen-b"
	if got := read(); registry.reads != 3 || got != 3 {
		t.Fatalf("after a rebuild: %d reads, coverage %d; want the new generation read at once", registry.reads, got)
	}
	registry.space, route.Generation.SpaceID = "large@1", "large@1"
	if got := read(); registry.reads != 4 || got != 4 {
		t.Fatalf("after a space promotion: %d reads, coverage %d; want the promoted space read at once", registry.reads, got)
	}
	registry.routing = &content.IngestionRouting{Default: "example.first", Routes: map[string]string{"text/plain": "example.second"}}
	route.Generation.IngestionRouting = registry.routing
	if got := read(); registry.reads != 5 || got != 5 {
		t.Fatalf("after a source-route promotion: %d reads, coverage %d; want new serving-owner coverage at once", registry.reads, got)
	}

}

// One Organization's or Corpus's coverage never answers another's, even for
// the same generation id, and a change of a served space's owner is read at
// once.
func TestCoverageCacheIsolatesOrganizationsCorporaAndOwners(t *testing.T) {
	now := time.Unix(0, 0)
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }}
	registry := &countingRegistry{generation: "gen-a", space: "small@1"}
	route := Route{CorpusID: "corpus", Generation: content.Generation{ID: "gen-a", SpaceID: "small@1"}}
	read := func(org string, r Route) int64 {
		t.Helper()
		spaces, _, err := cache.spaces(context.Background(), registry, org, r)
		if err != nil {
			t.Fatal(err)
		}
		return spaces[0].Segments
	}
	if got := read("org-a", route); got != 1 {
		t.Fatalf("first read: coverage %d", got)
	}
	if got := read("org-b", route); registry.reads != 2 || got != 2 {
		t.Fatalf("another Organization: %d reads, coverage %d; want its own read", registry.reads, got)
	}
	other := route
	other.CorpusID = "corpus-2"
	if got := read("org-a", other); registry.reads != 3 || got != 3 {
		t.Fatalf("another Corpus: %d reads, coverage %d; want its own read", registry.reads, got)
	}
	if got := read("org-a", route); registry.reads != 3 || got != 1 {
		t.Fatalf("cached Corpus: %d reads, coverage %d; want the first answer", registry.reads, got)
	}
	owned := route
	owned.Generation.Spaces = []content.GenerationSpace{{ID: "small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.first"}}
	moved := owned
	moved.Generation.Spaces = []content.GenerationSpace{{ID: "small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.second"}}
	if coverageKey("org-a", "corpus", owned.Generation) == coverageKey("org-a", "corpus", moved.Generation) {
		t.Fatal("a served space's new owner must change the coverage key")
	}
}

func BenchmarkCoverageCacheHit(b *testing.B) {
	g := content.Generation{ID: "gen-a", SpaceID: "small@1", SpacesProjected: true, Spaces: []content.GenerationSpace{
		{ID: "small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.text"},
		{ID: "image@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.image", Index: &content.VectorIndex{Quantization: content.QuantizationRQ8}},
	}, IngestionRouting: &content.IngestionRouting{Default: "example.text", Routes: map[string]string{"image/jpeg": "example.image"}}}
	registry := &generationRegistry{g: g}
	cache := &CoverageCache{TTL: time.Hour}
	route := Route{CorpusID: "corpus", Generation: g}
	ctx := context.Background()
	if _, _, err := cache.spaces(ctx, registry, "org", route); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := cache.spaces(ctx, registry, "org", route); err != nil {
			b.Fatal(err)
		}
	}
	if registry.reads != 1 {
		b.Fatalf("%d registry reads, want the first only", registry.reads)
	}
}

func BenchmarkCoverageKey(b *testing.B) {
	g := content.Generation{ID: "gen-a", SpaceID: "small@1", SpacesProjected: true, Spaces: []content.GenerationSpace{
		{ID: "small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.text"},
		{ID: "image@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.image", Index: &content.VectorIndex{Quantization: content.QuantizationRQ8}},
	}, IngestionRouting: &content.IngestionRouting{Default: "example.text", Routes: map[string]string{
		"image/jpeg":      "example.image",
		"application/pdf": "example.text",
	}}}
	b.ReportAllocs()
	for b.Loop() {
		_ = coverageKey("org", "corpus", g)
	}
}

func BenchmarkCoverageContext(b *testing.B) {
	policy := &coveragePolicy{current: 1, observed: 1}
	s := Service{
		Projection: MetadataProjection{Projection: coverageProjection{policy: policy}},
		Coverage:   &CoverageCache{TTL: time.Minute},
	}
	routes := []Route{{CorpusID: "corpus", Generation: content.Generation{ID: "gen-a", SpaceID: "small@1"}}}
	ctx := visibility.WithPrincipals(context.Background(), []string{"role:viewer", "group:engineering", "user:alice", "role:reader"})
	b.ReportAllocs()
	for b.Loop() {
		_ = s.coverageContext(ctx, "org", routes)
	}
}

// generationRegistry answers with a fixed generation and counts its reads.
type generationRegistry struct {
	g     content.Generation
	reads int
}

func (r *generationRegistry) VectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, int64, error) {
	r.reads++
	return r.g, []content.SpaceCoverage{{GenerationRole: content.SpaceServed}}, 1, nil
}

// Grant changes advance the canonical revision. Model the resolver on a
// second process, whose cached Sources can still report the old revision.
type coveragePolicy struct {
	visibility.Resolver
	current, observed int64
}

func (p *coveragePolicy) Sources(context.Context, string, string, []string) (visibility.Sources, error) {
	return visibility.Sources{Revision: p.observed}, nil
}

func (p *coveragePolicy) Current(_ context.Context, _ string, revisions map[string]int64) (bool, error) {
	same := revisions["corpus"] == p.current
	p.observed = p.current
	return same, nil
}

type coverageProjection struct {
	Projection
	policy *coveragePolicy
}

func (p coverageProjection) VisibilityResolver() visibility.Resolver { return p.policy }

type delegatedRegistry struct {
	g     content.Generation
	grant visibility.Grant
	reads int
}

func (r *delegatedRegistry) VectorSpaces(ctx context.Context, _, _ string) (content.Generation, []content.SpaceCoverage, int64, error) {
	r.reads++
	principals, _ := visibility.Principals(ctx)
	var count int64
	if r.grant.Allows(principals) {
		count = 1
	}
	return r.g, []content.SpaceCoverage{{Segments: count}}, count, nil
}

func TestDelegatedCoverageInvalidatesImmediatelyOnGrantRevocation(t *testing.T) {
	now := time.Unix(0, 0)
	policy := &coveragePolicy{current: 1, observed: 1}
	g := content.Generation{ID: "generation", SpaceID: "space"}
	registry := &delegatedRegistry{g: g, grant: visibility.Grant{
		Visibility: visibility.Restricted, AllowedPrincipals: []string{"role:reader"},
	}}
	s := Service{
		Registry:   registry,
		Projection: MetadataProjection{Projection: coverageProjection{policy: policy}},
		Coverage:   &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }},
	}
	routes := []Route{{CorpusID: "corpus", Generation: g}}
	read := func(principal string, want int64, reads int) {
		t.Helper()
		ctx := visibility.WithPrincipals(t.Context(), []string{principal})
		covered, err := s.resolveCoverage(ctx, "org", routes)
		if err != nil {
			t.Fatal(err)
		}
		if got := covered[0].total; got != want || registry.reads != reads {
			t.Fatalf("revision %d, principal %s: coverage %d, registry reads %d, want %d and %d", policy.current, principal, got, registry.reads, want, reads)
		}
	}
	read("role:reader", 1, 1)
	read("role:reader", 1, 1)
	read("role:other", 0, 2)
	registry.grant = visibility.Grant{}
	policy.current++
	read("role:reader", 0, 3) // Revoked while the old revision is locally cached.
	read("role:reader", 0, 4) // Cache under the newly observed revision.
	read("role:reader", 0, 4)
	now = now.Add(5 * time.Second)
	read("role:reader", 0, 5)
}

func TestCoverageKeyDeterminismAndCollisions(t *testing.T) {
	base := content.Generation{
		ID:              "gen-a",
		SpaceID:         "small@1",
		SpacesProjected: true,
		Spaces: []content.GenerationSpace{
			{ID: "small@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.text"},
			{
				ID: "image@1", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "example.image",
				Index: &content.VectorIndex{
					Quantization:        content.QuantizationRQ8,
					RescoreLimit:        -1,
					EF:                  -1,
					DynamicEFMin:        100,
					DynamicEFMax:        500,
					DynamicEFFactor:     8,
					InitialRescoreLimit: 64,
				},
			},
		},
		IngestionRouting: &content.IngestionRouting{
			Default: "example.text",
			Routes: map[string]string{
				"image/jpeg":       "example.image",
				"application/pdf":  "example.pdf",
				"text/plain":       "example.text",
				"text/markdown":    "example.text",
				"audio/mpeg":       "example.audio",
				"video/mp4":        "example.video",
				"image/png":        "example.image",
				"image/webp":       "example.image",
				"application/json": "example.text",
			},
		},
	}
	want := coverageKey("org", "corpus", base)
	for range 32 {
		if got := coverageKey("org", "corpus", base); got != want {
			t.Fatalf("coverageKey is not deterministic across map iterations: %x != %x", got, want)
		}
	}

	// Length-prefixed boundaries prevent field-boundary and NUL-byte collisions.
	if coverageKey("a", "bc", content.Generation{}) == coverageKey("ab", "c", content.Generation{}) {
		t.Fatal("distinct org/corpus splits must not collide")
	}
	if coverageKey("a\x00b", "c", content.Generation{}) == coverageKey("a", "b\x00c", content.Generation{}) {
		t.Fatal("embedded NUL bytes must not collide across fields")
	}

	// Every field that affects coverage must change the key.
	mutate := func(name string, fn func(*content.Generation)) {
		t.Helper()
		g := base
		g.Spaces = slices.Clone(base.Spaces)
		idxCopy := *base.Spaces[1].Index
		g.Spaces[1].Index = &idxCopy
		routesCopy := make(map[string]string, len(base.IngestionRouting.Routes))
		for k, v := range base.IngestionRouting.Routes {
			routesCopy[k] = v
		}
		g.IngestionRouting = &content.IngestionRouting{Default: base.IngestionRouting.Default, Routes: routesCopy}
		fn(&g)
		if coverageKey("org", "corpus", g) == want {
			t.Fatalf("mutation %q produced identical coverageKey", name)
		}
	}
	mutate("generation ID", func(g *content.Generation) { g.ID = "gen-b" })
	mutate("space ID", func(g *content.Generation) { g.SpaceID = "large@1" })
	mutate("spaces projected", func(g *content.Generation) { g.SpacesProjected = false })
	mutate("space metric", func(g *content.Generation) { g.Spaces[0].Metric = "dot" })
	mutate("space role", func(g *content.Generation) { g.Spaces[0].Role = content.SpaceEvaluation })
	mutate("space owner", func(g *content.Generation) { g.Spaces[0].OwnerPluginID = "example.other" })
	mutate("space index nil", func(g *content.Generation) { g.Spaces[1].Index = nil })
	mutate("index quantization", func(g *content.Generation) { g.Spaces[1].Index.Quantization = content.QuantizationRQ4 })
	mutate("index rescore limit", func(g *content.Generation) { g.Spaces[1].Index.RescoreLimit = 0 })
	mutate("index ef", func(g *content.Generation) { g.Spaces[1].Index.EF = 128 })
	mutate("index dynamic ef min", func(g *content.Generation) { g.Spaces[1].Index.DynamicEFMin = 150 })
	mutate("index dynamic ef max", func(g *content.Generation) { g.Spaces[1].Index.DynamicEFMax = 600 })
	mutate("index dynamic ef factor", func(g *content.Generation) { g.Spaces[1].Index.DynamicEFFactor = 4 })
	mutate("index initial rescore limit", func(g *content.Generation) { g.Spaces[1].Index.InitialRescoreLimit = 32 })
	mutate("routing nil", func(g *content.Generation) { g.IngestionRouting = nil })
	mutate("routing default", func(g *content.Generation) { g.IngestionRouting.Default = "example.other" })
	mutate("routing route value", func(g *content.Generation) { g.IngestionRouting.Routes["image/jpeg"] = "example.other" })
	mutate("routing route added", func(g *content.Generation) { g.IngestionRouting.Routes["text/csv"] = "example.text" })

	// Nil and empty Routes maps represent the same routing.
	nilRoutes := content.Generation{ID: "gen", SpaceID: "sp", IngestionRouting: &content.IngestionRouting{Default: "a"}}
	emptyRoutes := content.Generation{ID: "gen", SpaceID: "sp", IngestionRouting: &content.IngestionRouting{Default: "a", Routes: map[string]string{}}}
	if coverageKey("org", "corpus", nilRoutes) != coverageKey("org", "corpus", emptyRoutes) {
		t.Fatal("nil and empty IngestionRouting.Routes must share the same key")
	}

	// Large generation exceeding stack scratch buffer (>512 bytes) hashes cleanly.
	big := content.Generation{ID: strings.Repeat("g", 300), SpaceID: strings.Repeat("s", 300)}
	if coverageKey("org", "corpus", big) == coverageKey("org", "corpus", content.Generation{ID: strings.Repeat("g", 300), SpaceID: strings.Repeat("s", 299) + "x"}) {
		t.Fatal("large generation keys must distinguish trailing bytes")
	}
}

func TestHashPrincipalsOrderIndependentAndCollisionFree(t *testing.T) {
	input := []string{"role:viewer", "group:eng", "role:admin"}
	orig := slices.Clone(input)
	h1 := hashPrincipals(input)
	if !slices.Equal(input, orig) {
		t.Fatalf("hashPrincipals mutated caller slice: got %v, want %v", input, orig)
	}
	if h2 := hashPrincipals([]string{"role:admin", "role:viewer", "group:eng"}); h1 != h2 {
		t.Fatal("hashPrincipals must be independent of input order")
	}
	if hashPrincipals([]string{"ab", "c"}) == hashPrincipals([]string{"a", "bc"}) {
		t.Fatal("distinct principal boundaries must not collide")
	}
	if hashPrincipals([]string{}) == hashPrincipals([]string{""}) {
		t.Fatal("empty principal list must not collide with single empty principal")
	}
	if hashPrincipals([]string{"a\x00b"}) == hashPrincipals([]string{"a", "b"}) {
		t.Fatal("embedded NUL byte must not collide with separate principals")
	}

	// More than 8 principals (heap clone path) and long principals (>128 bytes).
	manyA := make([]string, 12)
	manyB := make([]string, 12)
	for i := range manyA {
		p := fmt.Sprintf("principal:%02d:%s", i, strings.Repeat("x", 150))
		manyA[i] = p
		manyB[len(manyB)-1-i] = p
	}
	if hashPrincipals(manyA) != hashPrincipals(manyB) {
		t.Fatal("large principal lists must hash identically regardless of order")
	}
}

type blockingRegistry struct {
	g           content.Generation
	calls       atomic.Int64
	started     chan context.Context
	release     chan struct{}
	ctxCanceled chan struct{}
	err         error
	panicVal    any
}

func (r *blockingRegistry) VectorSpaces(ctx context.Context, _, _ string) (content.Generation, []content.SpaceCoverage, int64, error) {
	n := r.calls.Add(1)
	if r.panicVal != nil {
		panic(r.panicVal)
	}
	if r.started != nil {
		r.started <- ctx
	}
	select {
	case <-r.release:
	case <-ctx.Done():
		if r.ctxCanceled != nil {
			select {
			case r.ctxCanceled <- struct{}{}:
			default:
			}
		}
		return content.Generation{}, nil, 0, ctx.Err()
	}
	if r.err != nil {
		return content.Generation{}, nil, 0, r.err
	}
	return r.g, []content.SpaceCoverage{{ID: r.g.SpaceID, GenerationRole: content.SpaceServed, Segments: n}}, n * 10, nil
}

func waitForInflightWaiters(t *testing.T, c *CoverageCache, key coverageCacheKey, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		call := c.inflight[key]
		got := 0
		if call != nil {
			got = call.waiters
		}
		c.mu.Unlock()
		if got == want {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("timed out waiting for %d in-flight waiters", want)
}

func TestCoverageCacheSingleflightCoalescesConcurrentMisses(t *testing.T) {
	var nowMu sync.Mutex
	now := time.Unix(0, 0)
	cache := &CoverageCache{
		TTL: 10 * time.Second,
		now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	}
	g := content.Generation{ID: "gen-a", SpaceID: "small@1"}
	route := Route{CorpusID: "corpus", Generation: g}
	key := coverageCacheKey{generation: coverageKey("org", route.CorpusID, route.Generation)}

	runBurst := func(wantCalls int64, wantTotal int64) {
		t.Helper()
		const callers = 16
		registry := &blockingRegistry{
			g:       g,
			started: make(chan context.Context, callers),
			release: make(chan struct{}),
		}
		type result struct {
			spaces []content.SpaceCoverage
			total  int64
			err    error
		}
		results := make(chan result, callers)
		var wg sync.WaitGroup
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				spaces, total, err := cache.spaces(context.Background(), registry, "org", route)
				results <- result{spaces, total, err}
			}()
		}
		<-registry.started
		waitForInflightWaiters(t, cache, key, callers)
		close(registry.release)
		wg.Wait()
		close(results)

		if got := registry.calls.Load(); got != wantCalls {
			t.Fatalf("registry calls = %d, want %d", got, wantCalls)
		}
		for res := range results {
			if res.err != nil {
				t.Fatalf("unexpected error: %v", res.err)
			}
			if res.total != wantTotal || len(res.spaces) != 1 || res.spaces[0].Segments != 1 {
				t.Fatalf("got spaces=%+v total=%d, want segments=1 total=%d", res.spaces, res.total, wantTotal)
			}
		}
		// Follow-up within TTL must hit cache without another registry read.
		if _, total, err := cache.spaces(context.Background(), registry, "org", route); err != nil || total != wantTotal || registry.calls.Load() != wantCalls {
			t.Fatalf("post-burst hit: err=%v total=%d calls=%d", err, total, registry.calls.Load())
		}
	}

	// Cold miss burst coalesces to one registry read.
	runBurst(1, 10)
	// Advance past TTL: concurrent TTL-expiry misses also coalesce to one registry read.
	nowMu.Lock()
	now = now.Add(11 * time.Second)
	nowMu.Unlock()
	runBurst(1, 10)
}

func TestCoverageCacheSingleflightCallerCancellationDoesNotFailSiblings(t *testing.T) {
	now := time.Unix(0, 0)
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }}
	g := content.Generation{ID: "gen-a", SpaceID: "small@1"}
	route := Route{CorpusID: "corpus", Generation: g}
	key := coverageCacheKey{generation: coverageKey("org", route.CorpusID, route.Generation)}
	registry := &blockingRegistry{
		g:       g,
		started: make(chan context.Context, 2),
		release: make(chan struct{}),
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	err1Ch := make(chan error, 1)
	go func() {
		_, _, err := cache.spaces(ctx1, registry, "org", route)
		err1Ch <- err
	}()
	callCtx := <-registry.started

	type res2 struct {
		total int64
		err   error
	}
	res2Ch := make(chan res2, 1)
	go func() {
		_, total, err := cache.spaces(context.Background(), registry, "org", route)
		res2Ch <- res2{total, err}
	}()
	waitForInflightWaiters(t, cache, key, 2)

	// Caller 1 aborts while the shared registry read is still in flight.
	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 error = %v, want context.Canceled", err)
	}
	if err := callCtx.Err(); err != nil {
		t.Fatalf("shared registry ctx canceled when sibling waiter still active: %v", err)
	}

	// Release the single registry read: sibling waiter succeeds and result is cached.
	close(registry.release)
	got2 := <-res2Ch
	if got2.err != nil || got2.total != 10 {
		t.Fatalf("sibling waiter got total=%d err=%v, want 10 and nil", got2.total, got2.err)
	}
	if got := registry.calls.Load(); got != 1 {
		t.Fatalf("registry calls = %d, want 1", got)
	}
	if _, total, err := cache.spaces(context.Background(), registry, "org", route); err != nil || total != 10 || registry.calls.Load() != 1 {
		t.Fatalf("cached read after sibling completion: total=%d err=%v calls=%d", total, err, registry.calls.Load())
	}
}

func TestCoverageCacheSingleflightCancelsInflightWhenAllWaitersLeave(t *testing.T) {
	now := time.Unix(0, 0)
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }}
	g := content.Generation{ID: "gen-a", SpaceID: "small@1"}
	route := Route{CorpusID: "corpus", Generation: g}
	key := coverageCacheKey{generation: coverageKey("org", route.CorpusID, route.Generation)}
	registry := &blockingRegistry{
		g:           g,
		started:     make(chan context.Context, 2),
		release:     make(chan struct{}),
		ctxCanceled: make(chan struct{}, 1),
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	err2Ch := make(chan error, 1)
	go func() {
		_, _, err := cache.spaces(ctx1, registry, "org", route)
		err1Ch <- err
	}()
	callCtx := <-registry.started
	go func() {
		_, _, err := cache.spaces(ctx2, registry, "org", route)
		err2Ch <- err
	}()
	waitForInflightWaiters(t, cache, key, 2)

	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 1 error = %v, want context.Canceled", err)
	}
	if callCtx.Err() != nil {
		t.Fatal("shared call canceled while second waiter still active")
	}

	// Second (last) waiter leaves -> shared DB call is canceled and evicted from inflight.
	cancel2()
	if err := <-err2Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller 2 error = %v, want context.Canceled", err)
	}
	select {
	case <-registry.ctxCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("shared registry call was not canceled after last waiter left")
	}

	// A new caller immediately starts a fresh read and succeeds.
	fresh := &generationRegistry{g: g}
	if _, total, err := cache.spaces(context.Background(), fresh, "org", route); err != nil || total != 1 || fresh.reads != 1 {
		t.Fatalf("fresh caller after all-waiters cancel: total=%d err=%v reads=%d", total, err, fresh.reads)
	}
}

func TestCoverageCacheSingleflightDoesNotCacheMovedGeneration(t *testing.T) {
	now := time.Unix(0, 0)
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }}
	route := Route{CorpusID: "corpus", Generation: content.Generation{ID: "gen-a", SpaceID: "small@1"}}
	key := coverageCacheKey{generation: coverageKey("org", route.CorpusID, route.Generation)}
	registry := &blockingRegistry{
		g:       content.Generation{ID: "gen-b", SpaceID: "small@1"},
		started: make(chan context.Context, 2),
		release: make(chan struct{}),
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, total, err := cache.spaces(context.Background(), registry, "org", route)
			if err == nil && total != 10 {
				err = fmt.Errorf("got total %d, want 10", total)
			}
			errs <- err
		}()
	}
	<-registry.started
	waitForInflightWaiters(t, cache, key, 2)
	close(registry.release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if registry.calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", registry.calls.Load())
	}
	// Because the returned generation moved, nothing was cached: next call hits registry again.
	next := &generationRegistry{g: route.Generation}
	if _, _, err := cache.spaces(context.Background(), next, "org", route); err != nil || next.reads != 1 {
		t.Fatalf("expected uncached read after generation move, err=%v reads=%d", err, next.reads)
	}
}

func TestCoverageCacheSingleflightRecoversPanicAndCleansUp(t *testing.T) {
	now := time.Unix(0, 0)
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }}
	g := content.Generation{ID: "gen-a", SpaceID: "small@1"}
	route := Route{CorpusID: "corpus", Generation: g}
	panicking := &blockingRegistry{g: g, panicVal: "boom"}
	if _, _, err := cache.spaces(context.Background(), panicking, "org", route); !errors.Is(err, ErrPanicked) {
		t.Fatalf("got err=%v, want ErrPanicked", err)
	}
	healthy := &generationRegistry{g: g}
	if _, total, err := cache.spaces(context.Background(), healthy, "org", route); err != nil || total != 1 || healthy.reads != 1 {
		t.Fatalf("subsequent call after panic failed: total=%d err=%v reads=%d", total, err, healthy.reads)
	}
}
