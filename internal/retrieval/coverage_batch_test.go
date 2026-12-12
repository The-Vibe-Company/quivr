package retrieval

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

type batchCountingRegistry struct {
	mu               sync.Mutex
	gens             map[string]content.Generation
	spaces           map[string][]content.SpaceCoverage
	singleCalls      int
	batchCalls       int
	batchArgs        [][]string
	describeCalls    int
	vectorCountCalls int
	missingCorpus    string
	err              error
	panicVal         any
}

func (r *batchCountingRegistry) VectorSpaces(_ context.Context, _, corpusID string) (content.Generation, []content.SpaceCoverage, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.singleCalls++
	r.vectorCountCalls++
	if r.panicVal != nil {
		panic(r.panicVal)
	}
	if r.err != nil {
		return content.Generation{}, nil, 0, r.err
	}
	return r.gens[corpusID], slices.Clone(r.spaces[corpusID]), 42, nil
}

func (r *batchCountingRegistry) DescribeVectorSpaces(_ context.Context, _, corpusID string) (content.Generation, []content.SpaceCoverage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.describeCalls++
	if r.panicVal != nil {
		panic(r.panicVal)
	}
	if r.err != nil {
		return content.Generation{}, nil, r.err
	}
	return r.gens[corpusID], r.spaces[corpusID], nil
}

func (r *batchCountingRegistry) DescribeVectorSpacesBatch(_ context.Context, _ string, corpusIDs []string) (map[string]content.Generation, map[string][]content.SpaceCoverage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.batchCalls++
	r.batchArgs = append(r.batchArgs, slices.Clone(corpusIDs))
	if r.panicVal != nil {
		panic(r.panicVal)
	}
	if r.err != nil {
		return nil, nil, r.err
	}
	// A registry may reuse immutable descriptions across callers, including
	// requests carrying delegated visibility.
	if r.missingCorpus == "" && len(corpusIDs) == len(r.gens) {
		return r.gens, r.spaces, nil
	}
	gens := make(map[string]content.Generation, len(corpusIDs))
	spaces := make(map[string][]content.SpaceCoverage, len(corpusIDs))
	for _, id := range corpusIDs {
		if id == r.missingCorpus {
			continue
		}
		gens[id] = r.gens[id]
		spaces[id] = slices.Clone(r.spaces[id])
	}
	return gens, spaces, nil
}

type nonBatchDescriptionsRegistry struct {
	mu            sync.Mutex
	gens          map[string]content.Generation
	spaces        map[string][]content.SpaceCoverage
	describeCalls int
}

func (r *nonBatchDescriptionsRegistry) VectorSpaces(_ context.Context, _, corpusID string) (content.Generation, []content.SpaceCoverage, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gens[corpusID], slices.Clone(r.spaces[corpusID]), 5, nil
}

func (r *nonBatchDescriptionsRegistry) DescribeVectorSpaces(_ context.Context, _, corpusID string) (content.Generation, []content.SpaceCoverage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.describeCalls++
	return r.gens[corpusID], slices.Clone(r.spaces[corpusID]), nil
}

func TestResolveCoverageBatchesMultiCorpusMissesInOneCall(t *testing.T) {
	now := time.Unix(0, 0)
	gens := map[string]content.Generation{}
	spaces := map[string][]content.SpaceCoverage{}
	var allRoutes []Route
	for i := range 5 {
		id := fmt.Sprintf("corpus-%d", i)
		g := content.Generation{ID: fmt.Sprintf("gen-%d", i), SpaceID: "space@1"}
		gens[id] = g
		spaces[id] = []content.SpaceCoverage{{RegisteredSpace: content.RegisteredSpace{VectorSpace: content.VectorSpace{ID: "space@1"}}, GenerationRole: content.SpaceServed, Segments: int64(i + 1), CoverageUnknown: true}}
		allRoutes = append(allRoutes, Route{CorpusID: id, Generation: g})
	}

	reg := &batchCountingRegistry{gens: gens, spaces: spaces}
	svc := Service{
		Registry: reg,
		Coverage: &CoverageCache{TTL: time.Minute, now: func() time.Time { return now }},
	}

	// Cold search across first 3 corpora -> 1 batch call with all 3 in order.
	covered, err := svc.resolveCoverage(t.Context(), "org", allRoutes[:3])
	if err != nil {
		t.Fatal(err)
	}
	if len(covered) != 3 || covered[0].spaces[0].Segments != 1 || covered[2].spaces[0].Segments != 3 {
		t.Fatalf("unexpected cold coverage: %+v", covered)
	}
	if reg.batchCalls != 1 || reg.singleCalls != 0 || !slices.Equal(reg.batchArgs[0], []string{"corpus-0", "corpus-1", "corpus-2"}) {
		t.Fatalf("cold batch calls=%d single=%d args=%v", reg.batchCalls, reg.singleCalls, reg.batchArgs)
	}

	// Mixed hit/miss search across all 5 corpora -> 1 batch call for ONLY the 2 misses.
	covered, err = svc.resolveCoverage(t.Context(), "org", allRoutes)
	if err != nil {
		t.Fatal(err)
	}
	if len(covered) != 5 || covered[4].spaces[0].Segments != 5 {
		t.Fatalf("unexpected mixed coverage: %+v", covered)
	}
	if reg.batchCalls != 2 || reg.singleCalls != 0 || !slices.Equal(reg.batchArgs[1], []string{"corpus-3", "corpus-4"}) {
		t.Fatalf("mixed batch calls=%d single=%d args=%v", reg.batchCalls, reg.singleCalls, reg.batchArgs)
	}

	// Warm search across all 5 corpora -> 0 registry calls.
	if _, err := svc.resolveCoverage(t.Context(), "org", allRoutes); err != nil {
		t.Fatal(err)
	}
	if reg.batchCalls != 2 || reg.singleCalls != 0 {
		t.Fatalf("warm search made unexpected calls: batch=%d single=%d", reg.batchCalls, reg.singleCalls)
	}

	// Single-corpus miss after TTL expiry uses single-corpus path cleanly.
	now = now.Add(2 * time.Minute)
	if _, err := svc.resolveCoverage(t.Context(), "org", allRoutes[:1]); err != nil {
		t.Fatal(err)
	}
	if reg.batchCalls != 2 || reg.singleCalls != 1 {
		t.Fatalf("single-route miss calls: batch=%d single=%d, want 2 and 1", reg.batchCalls, reg.singleCalls)
	}
}

// A recurring batch arrives after every count is due again. Even then,
// later Corpora must get a turn without issuing extra background counts.
func TestCoverageRefreshFairness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := &batchCountingRegistry{gens: map[string]content.Generation{}, spaces: map[string][]content.SpaceCoverage{}}
		newRoute := func(id string) Route {
			g := content.Generation{ID: "gen-" + id, SpaceID: "space"}
			reg.gens[id] = g
			reg.spaces[id] = []content.SpaceCoverage{{RegisteredSpace: content.RegisteredSpace{VectorSpace: content.VectorSpace{ID: "space"}}, CoverageUnknown: true}}
			return Route{CorpusID: id, Generation: g}
		}
		routes := []Route{newRoute("a"), newRoute("b"), newRoute("c"), newRoute("d")}
		svc := Service{
			Registry: NewSpaceSnapshots(t.Context(), reg, 10*time.Second),
			Coverage: &CoverageCache{TTL: 5 * time.Second},
		}
		const interval = 11 * time.Second // each snapshot is due again at the next search
		for round := 0; round <= 2*len(routes); round++ {
			if round > 0 {
				time.Sleep(interval) // synctest virtual clock
			}
			// A fixed order must not starve the tail. Once every Corpus has
			// data, new arrivals must not starve overdue refreshes either.
			batch := routes
			if round >= len(routes) {
				batch = append(batch, newRoute(fmt.Sprintf("new-%d", round)))
			}
			covered, err := svc.resolveCoverage(t.Context(), "org", batch)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if reg.vectorCountCalls != round+1 {
				t.Fatalf("want one count per batch, got %d after %d batches", reg.vectorCountCalls, round+1)
			}
			if round >= len(routes) {
				for i, r := range routes {
					sp := covered[i].spaces[0]
					if sp.CoverageUnknown || sp.CoverageAgeMS == nil || *sp.CoverageAgeMS > interval.Milliseconds()*int64(len(routes)) {
						t.Errorf("Corpus %s missed its refresh after %d opportunities", r.CorpusID, round)
					}
				}
			}
		}
	})
}

func TestResolveCoverageBatchThroughSpaceSnapshotsOverlaysCachedSnapshots(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g0 := content.Generation{ID: "gen-0", SpaceID: "space@1"}
	g1 := content.Generation{ID: "gen-1", SpaceID: "space@1"}
	one := int64(1)
	reg := &batchCountingRegistry{
		gens: map[string]content.Generation{"c0": g0, "c1": g1},
		spaces: map[string][]content.SpaceCoverage{
			"c0": {{RegisteredSpace: content.RegisteredSpace{VectorSpace: content.VectorSpace{ID: "space@1"}}, GenerationRole: content.SpaceServed, ServingSegments: &one, CoverageUnknown: true}},
			"c1": {{RegisteredSpace: content.RegisteredSpace{VectorSpace: content.VectorSpace{ID: "space@1"}}, GenerationRole: content.SpaceServed, ServingSegments: &one, CoverageUnknown: true}},
		},
	}
	snapshots := NewSpaceSnapshots(ctx, reg, time.Hour)
	// Pre-warm c0's background snapshot without touching c1.
	ten := int64(10)
	key0 := snapshotKey("org", "c0", g0)
	snapshots.mu.Lock()
	e0 := snapshots.entry(key0, time.Now())
	e0.spaces = map[string]content.SpaceCoverage{"space@1": {Segments: 9, TotalSegments: &ten, VersionsCovered: 3}}
	e0.total = 10
	e0.observed = time.Now()
	e0.next = time.Now().Add(time.Hour)
	snapshots.mu.Unlock()

	svc := Service{
		Registry: snapshots,
		Coverage: &CoverageCache{TTL: time.Minute},
	}
	routes := []Route{{CorpusID: "c0", Generation: g0}, {CorpusID: "c1", Generation: g1}}
	covered, err := svc.resolveCoverage(ctx, "org", routes)
	if err != nil {
		t.Fatal(err)
	}
	if reg.batchCalls != 1 || reg.describeCalls != 0 {
		t.Fatalf("SpaceSnapshots batchCalls=%d describeCalls=%d, want 1 and 0", reg.batchCalls, reg.describeCalls)
	}
	// c0 overlaid warm snapshot; c1 remained CoverageUnknown=true.
	if covered[0].total != 10 || covered[0].spaces[0].Segments != 9 || covered[0].spaces[0].CoverageUnknown || covered[0].spaces[0].CoverageAgeMS == nil {
		t.Fatalf("c0 did not receive warm snapshot overlay: %+v", covered[0])
	}
	if covered[1].total != 0 || !covered[1].spaces[0].CoverageUnknown {
		t.Fatalf("c1 unexpectedly overlaid snapshot: %+v", covered[1])
	}

	// Delegated visibility must skip snapshot overlay and still batch in 1 call.
	delegated := visibility.WithPrincipals(ctx, []string{"role:reader"})
	coveredDel, err := svc.resolveCoverage(delegated, "org", routes)
	if err != nil {
		t.Fatal(err)
	}
	if reg.batchCalls != 2 || reg.describeCalls != 0 {
		t.Fatalf("delegated SpaceSnapshots batchCalls=%d describeCalls=%d, want 2 and 0", reg.batchCalls, reg.describeCalls)
	}
	if coveredDel[0].total != 0 || !coveredDel[0].spaces[0].CoverageUnknown {
		t.Fatalf("delegated search leaked non-delegated snapshot counts: %+v", coveredDel[0])
	}
	// The status endpoint uses the same descriptions one Corpus at a time.
	if _, _, _, err := snapshots.StatusVectorSpaces(ctx, "org", "c0"); err != nil {
		t.Fatal(err)
	}
	if _, spaces, _, err := snapshots.StatusVectorSpaces(delegated, "org", "c0"); err != nil || !spaces[0].CoverageUnknown {
		t.Fatalf("status leaked non-delegated counts: %v, %v", spaces, err)
	}
}

func TestResolveCoverageBatchFallbackForNonBatchRegistry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g0 := content.Generation{ID: "gen-0", SpaceID: "space@1"}
	g1 := content.Generation{ID: "gen-1", SpaceID: "space@1"}
	reg := &nonBatchDescriptionsRegistry{
		gens: map[string]content.Generation{"c0": g0, "c1": g1},
		spaces: map[string][]content.SpaceCoverage{
			"c0": {{GenerationRole: content.SpaceServed, Segments: 1}},
			"c1": {{GenerationRole: content.SpaceServed, Segments: 2}},
		},
	}
	snapshots := NewSpaceSnapshots(ctx, reg, time.Hour)
	svc := Service{Registry: snapshots, Coverage: &CoverageCache{TTL: time.Minute}}
	routes := []Route{{CorpusID: "c0", Generation: g0}, {CorpusID: "c1", Generation: g1}}
	covered, err := svc.resolveCoverage(ctx, "org", routes)
	if err != nil {
		t.Fatal(err)
	}
	if len(covered) != 2 || reg.describeCalls != 2 {
		t.Fatalf("non-batch fallback got len=%d describeCalls=%d, want 2 and 2", len(covered), reg.describeCalls)
	}
}

func TestResolveCoverageBatchWithNilCacheDeduplicatesCorpora(t *testing.T) {
	g0 := content.Generation{ID: "gen-0", SpaceID: "space@1"}
	g1 := content.Generation{ID: "gen-1", SpaceID: "space@1"}
	reg := &batchCountingRegistry{
		gens: map[string]content.Generation{"c0": g0, "c1": g1},
		spaces: map[string][]content.SpaceCoverage{
			"c0": {{GenerationRole: content.SpaceServed, Segments: 11}},
			"c1": {{GenerationRole: content.SpaceServed, Segments: 22}},
		},
	}
	svc := Service{Registry: reg, Coverage: nil}
	routes := []Route{
		{CorpusID: "c0", Generation: g0},
		{CorpusID: "c1", Generation: g1},
		{CorpusID: "c0", Generation: g0},
	}
	covered, err := svc.resolveCoverage(t.Context(), "org", routes)
	if err != nil {
		t.Fatal(err)
	}
	if reg.batchCalls != 1 || !slices.Equal(reg.batchArgs[0], []string{"c0", "c1"}) {
		t.Fatalf("nil-cache batch calls=%d args=%v", reg.batchCalls, reg.batchArgs)
	}
	if covered[0].spaces[0].Segments != 11 || covered[1].spaces[0].Segments != 22 || covered[2].spaces[0].Segments != 11 {
		t.Fatalf("unexpected nil-cache results: %+v", covered)
	}
}

type blockingBatchRegistry struct {
	gens         map[string]content.Generation
	batchCalls   atomic.Int64
	singleCalls  atomic.Int64
	batchStarted chan context.Context
	batchRelease chan struct{}
	batchCancel  chan struct{}
}

func (r *blockingBatchRegistry) VectorSpaces(_ context.Context, _, corpusID string) (content.Generation, []content.SpaceCoverage, int64, error) {
	n := r.singleCalls.Add(1)
	return r.gens[corpusID], []content.SpaceCoverage{{ID: corpusID, GenerationRole: content.SpaceServed, Segments: n}}, 100 + n, nil
}

func (r *blockingBatchRegistry) DescribeVectorSpacesBatch(ctx context.Context, _ string, corpusIDs []string) (map[string]content.Generation, map[string][]content.SpaceCoverage, error) {
	n := r.batchCalls.Add(1)
	if r.batchStarted != nil {
		r.batchStarted <- ctx
	}
	select {
	case <-r.batchRelease:
	case <-ctx.Done():
		if r.batchCancel != nil {
			select {
			case r.batchCancel <- struct{}{}:
			default:
			}
		}
		return nil, nil, ctx.Err()
	}
	gens := make(map[string]content.Generation, len(corpusIDs))
	spaces := make(map[string][]content.SpaceCoverage, len(corpusIDs))
	for _, id := range corpusIDs {
		gens[id] = r.gens[id]
		spaces[id] = []content.SpaceCoverage{{ID: id, GenerationRole: content.SpaceServed, Segments: n}}
	}
	return gens, spaces, nil
}

func TestResolveCoverageBatchSingleflightCoalescesAndIsolatesCancellation(t *testing.T) {
	g := func(id string) content.Generation { return content.Generation{ID: "gen-" + id, SpaceID: "space@1"} }
	gens := map[string]content.Generation{"c1": g("1"), "c2": g("2"), "c3": g("3"), "c4": g("4")}
	reg := &blockingBatchRegistry{
		gens:         gens,
		batchStarted: make(chan context.Context, 2),
		batchRelease: make(chan struct{}),
	}
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return time.Unix(0, 0) }}
	svc := Service{Registry: reg, Coverage: cache}

	// Request A starts a batch for [c1, c2, c3].
	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	errACh := make(chan error, 1)
	go func() {
		_, err := svc.resolveCoverage(ctxA, "org", []Route{
			{CorpusID: "c1", Generation: gens["c1"]},
			{CorpusID: "c2", Generation: gens["c2"]},
			{CorpusID: "c3", Generation: gens["c3"]},
		})
		errACh <- err
	}()
	batchCtx := <-reg.batchStarted

	// Request B concurrently asks for [c2, c4]: c2 joins Request A's inflight call;
	// only c4 fetches via single-route load.
	type resB struct {
		covered []routeCoverage
		err     error
	}
	resBCh := make(chan resB, 1)
	go func() {
		cov, err := svc.resolveCoverage(t.Context(), "org", []Route{
			{CorpusID: "c2", Generation: gens["c2"]},
			{CorpusID: "c4", Generation: gens["c4"]},
		})
		resBCh <- resB{cov, err}
	}()
	keyC2 := coverageCacheKey{generation: coverageKey("org", "c2", gens["c2"])}
	waitForInflightWaiters(t, cache, keyC2, 2)

	// Cancel Request A: c1 & c3 have no remaining waiters, but c2 still has Request B,
	// so the shared batch context MUST remain live.
	cancelA()
	if err := <-errACh; !errors.Is(err, context.Canceled) {
		t.Fatalf("Request A err=%v, want context.Canceled", err)
	}
	if err := batchCtx.Err(); err != nil {
		t.Fatalf("shared batch canceled while sibling waiter on c2 still active: %v", err)
	}

	// No reader remains for c1. A new search can refresh it while the old
	// batch is still serving c2. Both reads have the same cache timestamp.
	fresh := &batchCountingRegistry{
		gens:   gens,
		spaces: map[string][]content.SpaceCoverage{"c1": {{ID: "space@1", Segments: 99}}},
	}
	readC1 := func() {
		t.Helper()
		spaces, _, err := cache.spaces(t.Context(), fresh, "org", Route{CorpusID: "c1", Generation: gens["c1"]})
		if err != nil || len(spaces) != 1 || spaces[0].Segments != 99 || fresh.singleCalls != 1 {
			t.Errorf("c1: want updated coverage of 99 from one read, got %+v after %d reads, err=%v", spaces, fresh.singleCalls, err)
		}
	}
	readC1()
	close(reg.batchRelease)
	gotB := <-resBCh
	readC1()
	if gotB.err != nil || len(gotB.covered) != 2 || gotB.covered[0].spaces[0].ID != "c2" || gotB.covered[1].spaces[0].ID != "c4" {
		t.Fatalf("Request B failed: %+v", gotB)
	}
	if reg.batchCalls.Load() != 1 || reg.singleCalls.Load() != 1 {
		t.Fatalf("calls: batch=%d single=%d, want 1 and 1", reg.batchCalls.Load(), reg.singleCalls.Load())
	}
}

func TestResolveCoverageBatchCancelsInflightWhenAllWaitersLeave(t *testing.T) {
	g := func(id string) content.Generation { return content.Generation{ID: "gen-" + id, SpaceID: "space@1"} }
	gens := map[string]content.Generation{"c1": g("1"), "c2": g("2")}
	reg := &blockingBatchRegistry{
		gens:         gens,
		batchStarted: make(chan context.Context, 1),
		batchRelease: make(chan struct{}),
		batchCancel:  make(chan struct{}, 1),
	}
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return time.Unix(0, 0) }}
	svc := Service{Registry: reg, Coverage: cache}

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	routes := []Route{{CorpusID: "c1", Generation: gens["c1"]}, {CorpusID: "c2", Generation: gens["c2"]}}
	go func() {
		_, err := svc.resolveCoverage(ctx, "org", routes)
		errCh <- err
	}()
	<-reg.batchStarted
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	select {
	case <-reg.batchCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("batch DB call was not canceled when all waiters left")
	}

	// Next caller starts fresh and succeeds cleanly.
	fresh := &batchCountingRegistry{
		gens: gens,
		spaces: map[string][]content.SpaceCoverage{
			"c1": {{ID: "c1", GenerationRole: content.SpaceServed}},
			"c2": {{ID: "c2", GenerationRole: content.SpaceServed}},
		},
	}
	svc.Registry = fresh
	if _, err := svc.resolveCoverage(t.Context(), "org", routes); err != nil || fresh.batchCalls != 1 {
		t.Fatalf("fresh caller after cancel: err=%v batchCalls=%d", err, fresh.batchCalls)
	}
}

func TestResolveCoverageBatchMovedGenerationPanicAndMissingKey(t *testing.T) {
	g1 := content.Generation{ID: "gen-1", SpaceID: "space@1"}
	g2 := content.Generation{ID: "gen-2", SpaceID: "space@1"}
	g2Moved := content.Generation{ID: "gen-2-moved", SpaceID: "space@1"}
	routes := []Route{{CorpusID: "c1", Generation: g1}, {CorpusID: "c2", Generation: g2}}

	// 1. Moved generation for c2: c1 is cached, c2 is NOT cached.
	reg := &batchCountingRegistry{
		gens: map[string]content.Generation{"c1": g1, "c2": g2Moved},
		spaces: map[string][]content.SpaceCoverage{
			"c1": {{ID: "c1", GenerationRole: content.SpaceServed}},
			"c2": {{ID: "c2", GenerationRole: content.SpaceServed}},
		},
	}
	cache := &CoverageCache{TTL: time.Minute, now: func() time.Time { return time.Unix(0, 0) }}
	svc := Service{Registry: reg, Coverage: cache}
	if _, err := svc.resolveCoverage(t.Context(), "org", routes); err != nil {
		t.Fatal(err)
	}
	// Follow-up: c1 hits cache, only c2 re-fetches via single-route load.
	reg.gens["c2"] = g2
	if _, err := svc.resolveCoverage(t.Context(), "org", routes); err != nil {
		t.Fatal(err)
	}
	if reg.batchCalls != 1 || reg.singleCalls != 1 {
		t.Fatalf("moved generation follow-up: batch=%d single=%d, want 1 and 1", reg.batchCalls, reg.singleCalls)
	}

	// 2. Panic inside DescribeVectorSpacesBatch recovers as ErrPanicked and cleans up inflight.
	panicReg := &batchCountingRegistry{panicVal: "boom"}
	svc2 := Service{Registry: panicReg, Coverage: &CoverageCache{TTL: time.Minute}}
	if _, err := svc2.resolveCoverage(t.Context(), "org", routes); !errors.Is(err, ErrPanicked) {
		t.Fatalf("panic batch err=%v, want ErrPanicked", err)
	}
	svc2.Registry = reg
	if _, err := svc2.resolveCoverage(t.Context(), "org", routes); err != nil {
		t.Fatalf("subsequent call after panic failed: %v", err)
	}

	// 3. Missing corpus key in batch result fails closed.
	missingReg := &batchCountingRegistry{
		gens:          map[string]content.Generation{"c1": g1, "c2": g2},
		spaces:        map[string][]content.SpaceCoverage{"c1": {{ID: "c1"}}, "c2": {{ID: "c2"}}},
		missingCorpus: "c2",
	}
	svc3 := Service{Registry: missingReg, Coverage: &CoverageCache{TTL: time.Minute}}
	if _, err := svc3.resolveCoverage(t.Context(), "org", routes); err == nil {
		t.Fatal("missing corpus in batch result unexpectedly succeeded")
	}
}

// The routed generation and registry are read separately. A promotion
// between those reads must never send a query into an evaluation space.
func TestResolveCoverageRejectsPromotionDuringLookup(t *testing.T) {
	before := content.Generation{ID: "original", SpaceID: "text", SpacesProjected: true, Spaces: []content.GenerationSpace{
		{ID: "text", Role: content.SpaceServed, OwnerPluginID: "example.text"},
		{ID: "image", Role: content.SpaceEvaluation, OwnerPluginID: "example.image"},
	}}
	other := content.Generation{ID: "stable", SpaceID: "text"}
	for _, tc := range []struct {
		name    string
		current content.Generation
		spaces  []content.SpaceCoverage
	}{
		{"primary space", content.Generation{ID: "rebuilt", SpaceID: "large"}, []content.SpaceCoverage{{ID: "large", GenerationRole: content.SpaceServed}}},
		{"second owner", content.Generation{ID: "original", SpaceID: "text", SpacesProjected: true, Spaces: []content.GenerationSpace{
			{ID: "text", Role: content.SpaceServed, OwnerPluginID: "example.text"}, {ID: "image", Role: content.SpaceServed, OwnerPluginID: "example.image"},
		}}, []content.SpaceCoverage{{ID: "text", GenerationRole: content.SpaceServed}, {ID: "image", GenerationRole: content.SpaceServed}}},
	} {
		reg := &batchCountingRegistry{
			gens:   map[string]content.Generation{"c1": other, "c2": tc.current},
			spaces: map[string][]content.SpaceCoverage{"c1": {{ID: "text", GenerationRole: content.SpaceServed}}, "c2": tc.spaces},
		}
		for _, batch := range []bool{false, true} {
			for _, cached := range []bool{false, true} {
				routes := []Route{{CorpusID: "c2", Generation: before}}
				if batch {
					routes = append(routes, Route{CorpusID: "c1", Generation: other})
				}
				svc := Service{Registry: reg}
				if cached {
					svc.Coverage = &CoverageCache{TTL: time.Minute}
				}
				if _, err := svc.resolveCoverage(t.Context(), "org", routes); !errors.Is(err, ErrRouteChanged) {
					t.Errorf("%s batch=%t cached=%t: got %v, want a route change before ranking", tc.name, batch, cached, err)
				}
				routes[0].Generation = tc.current
				if _, err := svc.resolveCoverage(t.Context(), "org", routes); err != nil {
					t.Fatalf("%s batch=%t cached=%t: current route failed: %v", tc.name, batch, cached, err)
				}
			}
		}
	}
}
