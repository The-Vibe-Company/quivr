package retrieval_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// latentControlPlane is the routing and space registry of a search, each call
// answering after delay(corpus). It counts calls and the most in flight.
type latentControlPlane struct {
	delay func(corpusID string) time.Duration
	// evaluation gives each Corpus its own evaluation space, so the order of
	// the spaces offered to the ranker shows the order routes were resolved in.
	evaluation bool
	// refuse fails a Corpus's routing read; stale routes it to a generation of
	// another recipe; forbid refuses the authorization.
	refuse map[string]bool
	stale  map[string]bool
	forbid bool

	authorizations, generations, coverage atomic.Int64
	inFlight, peak                        atomic.Int64
}

func (c *latentControlPlane) wait(ctx context.Context, id string) error {
	n := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for p := c.peak.Load(); n > p && !c.peak.CompareAndSwap(p, n); p = c.peak.Load() {
	}
	if c.delay == nil {
		return nil
	}
	timer := time.NewTimer(c.delay(id))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *latentControlPlane) Authorize(ctx context.Context, _ corpus.Scope, _ []string) error {
	c.authorizations.Add(1)
	if err := c.wait(ctx, ""); err != nil {
		return err
	}
	if c.forbid {
		return corpus.ErrForbidden
	}
	return nil
}

func (c *latentControlPlane) generation(id string) content.Generation {
	g := pluginGeneration("gen-"+id, true, "space")
	g.Spaces[0].Role = content.SpaceServed
	if c.evaluation {
		g.Spaces = append(g.Spaces, content.GenerationSpace{ID: "eval-" + id, Metric: "cosine", Role: content.SpaceEvaluation})
	}
	if c.stale[id] {
		g.ProfileVersion = "another.recipe.v0"
	}
	return g
}

func (c *latentControlPlane) Generation(ctx context.Context, _ string, id string) (content.Generation, error) {
	c.generations.Add(1)
	if err := c.wait(ctx, id); err != nil {
		return content.Generation{}, err
	}
	if c.refuse[id] {
		return content.Generation{}, errors.New("routing store unavailable")
	}
	return c.generation(id), nil
}

func (c *latentControlPlane) VectorSpaces(ctx context.Context, _ string, id string) (content.Generation, []content.SpaceCoverage, int64, error) {
	c.coverage.Add(1)
	if err := c.wait(ctx, id); err != nil {
		return content.Generation{}, nil, 0, err
	}
	g := c.generation(id)
	out := []content.SpaceCoverage{}
	for _, sp := range g.Spaces {
		cov := content.SpaceCoverage{GenerationRole: sp.Role, Segments: 1}
		cov.ID, cov.Metric, cov.QueryModalities = sp.ID, "cosine", []string{"text"}
		cov.VectorSpace.Dimensions = 1
		out = append(out, cov)
	}
	return g, out, 1, nil
}

func controlPlaneService(cp *latentControlPlane, r *scriptedRanker) retrieval.Service {
	s := service(&fakeProjection{}, &fakeEmbeddings{})
	s.Routing, s.Registry, s.Ranker = cp, cp, r
	return s
}

func corpusIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = "c" + strconv.Itoa(i)
	}
	return ids
}

// A search reads its authorization and each Corpus's routing and space
// coverage. Authorization and routing are independent, so with 2 ms of
// storage latency each, a one-Corpus search pays two round trips, not three,
// and a 16-Corpus search not 33, while issuing exactly as many reads, at most
// four at once, and offering the ranker routes in request order however the
// reads interleave. The fake clock makes the latency budget exact.
func TestControlPlaneFanOut(t *testing.T) {
	const latency = 2 * time.Millisecond
	for _, tc := range []struct {
		corpora int
		budget  time.Duration
	}{
		// One Corpus: authorize beside routing, then cover.
		{corpora: 1, budget: 2*latency + time.Millisecond},
		{corpora: 3, budget: 2*latency + time.Millisecond},
		{corpora: 4, budget: 12 * time.Millisecond},
		{corpora: 16, budget: 25 * time.Millisecond},
	} {
		t.Run(fmt.Sprintf("%d corpora", tc.corpora), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cp := &latentControlPlane{delay: func(string) time.Duration { return latency }}
				r := &scriptedRanker{answer: passthrough}
				started := time.Now()
				_, err := controlPlaneService(cp, r).Search(t.Context(), searchScope, retrieval.Request{Query: "lanterne", CorpusIDs: corpusIDs(tc.corpora)})
				elapsed := time.Since(started)
				if err != nil {
					t.Fatal(err)
				}
				if a, g, c := cp.authorizations.Load(), cp.generations.Load(), cp.coverage.Load(); a != 1 || g != int64(tc.corpora) || c != int64(tc.corpora) {
					t.Fatalf("control plane reads: %d authorizations, %d routings, %d coverages; want 1, %d, %d", a, g, c, tc.corpora, tc.corpora)
				}
				if peak := cp.peak.Load(); peak > 4 {
					t.Fatalf("%d control-plane reads in flight at once, want at most 4", peak)
				}
				t.Logf("%d corpora: control plane %v (budget %v), %d reads in flight at most", tc.corpora, elapsed, tc.budget, cp.peak.Load())
				if elapsed > tc.budget {
					t.Fatalf("control plane of %d corpora took %v at %v per read, want at most %v", tc.corpora, elapsed, latency, tc.budget)
				}
			})
		})
	}

	t.Run("routes keep request order", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ids := corpusIDs(6)
			// Later Corpora answer first.
			cp := &latentControlPlane{evaluation: true, delay: func(id string) time.Duration {
				i, _ := strconv.Atoi(strings.TrimPrefix(id, "c"))
				return time.Duration(len(ids)-i) * time.Millisecond
			}}
			r := &scriptedRanker{answer: passthrough}
			if _, err := controlPlaneService(cp, r).Search(t.Context(), searchScope, retrieval.Request{Query: "lanterne", CorpusIDs: ids}); err != nil {
				t.Fatal(err)
			}
			want := []string{"space"}
			for _, id := range ids {
				want = append(want, "eval-"+id)
			}
			var got []string
			for _, sp := range r.sent[0].Spaces {
				got = append(got, sp.ID)
			}
			if !slices.Equal(got, want) || !slices.Equal(r.sent[0].Scope.CorpusIDs, ids) {
				t.Fatalf("ranker offered spaces %v for corpora %v; want %v for %v", got, r.sent[0].Scope.CorpusIDs, want, ids)
			}
		})
	})

	// The lowest failing Corpus decides the error, as when routes were read
	// one by one, even though a later one fails first.
	t.Run("lowest corpus error wins", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			refuse, stale string
			forbid        bool
			want          error
		}{
			{name: "unavailable before stale", refuse: "c1", stale: "c3", want: retrieval.ErrUnavailable},
			{name: "stale before unavailable", refuse: "c3", stale: "c1", want: retrieval.ErrUnsupported},
			// Routing reads answer before authorization does; its refusal
			// still decides, and no route reaches the ranker.
			{name: "forbidden before routing", forbid: true, refuse: "c1", stale: "c3", want: corpus.ErrForbidden},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ids := corpusIDs(6)
					cp := &latentControlPlane{forbid: tc.forbid, refuse: map[string]bool{tc.refuse: true}, stale: map[string]bool{tc.stale: true}, delay: func(id string) time.Duration {
						if id == "" {
							return time.Duration(len(ids)+1) * time.Millisecond
						}
						i, _ := strconv.Atoi(strings.TrimPrefix(id, "c"))
						return time.Duration(len(ids)-i) * time.Millisecond
					}}
					r := &scriptedRanker{answer: passthrough}
					_, err := controlPlaneService(cp, r).Search(t.Context(), searchScope, retrieval.Request{Query: "lanterne", CorpusIDs: ids})
					if !errors.Is(err, tc.want) {
						t.Fatalf("search error %v, want %v from the first failing read", err, tc.want)
					}
					if len(r.sent) != 0 {
						t.Fatalf("ranker received %d rounds, want none after a failed read", len(r.sent))
					}
				})
			})
		}
	})
}

type batchedControlPlane struct {
	*latentControlPlane
	batches int
}

func (c *batchedControlPlane) AuthorizeAndRoute(_ context.Context, _ corpus.Scope, ids []string) ([]content.Generation, []error, error) {
	c.batches++
	generations := make([]content.Generation, len(ids))
	for i, id := range ids {
		generations[i] = c.generation(id)
	}
	return generations, make([]error, len(ids)), nil
}

func TestSearchBatchRoutingPreservesRankerInputs(t *testing.T) {
	cp := &latentControlPlane{evaluation: true}
	q := retrieval.Request{Query: "lanterne", CorpusIDs: []string{"c2", "c1", "c0"}}
	separateRanker := &scriptedRanker{answer: passthrough}
	if _, err := controlPlaneService(cp, separateRanker).Search(t.Context(), searchScope, q); err != nil {
		t.Fatal(err)
	}
	batchRanker := &scriptedRanker{answer: passthrough}
	batchCP := &batchedControlPlane{latentControlPlane: &latentControlPlane{evaluation: true}}
	s := controlPlaneService(batchCP.latentControlPlane, batchRanker)
	s.Routing = batchCP
	if _, err := s.Search(t.Context(), searchScope, q); err != nil {
		t.Fatal(err)
	}
	if batchCP.batches != 1 || batchCP.authorizations.Load() != 0 || batchCP.generations.Load() != 0 {
		t.Fatalf("batch routing made %d batched, %d authorization and %d generation calls", batchCP.batches, batchCP.authorizations.Load(), batchCP.generations.Load())
	}
	if len(batchRanker.sent) == 0 || !reflect.DeepEqual(batchRanker.sent[0].Spaces, separateRanker.sent[0].Spaces) ||
		!slices.Equal(batchRanker.sent[0].Scope.CorpusIDs, q.CorpusIDs) {
		t.Fatalf("batch routing changed the ordered Corpus and space inputs to the ranker: %+v", batchRanker.sent)
	}
}

// principalProjection records the principals each keyword query ran under.
type principalProjection struct {
	*rebuildProjection
	mu      sync.Mutex
	keyword [][]string
}

func (p *principalProjection) Search(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if q.Mode == "lexical" {
		principals, _ := visibility.Principals(ctx)
		p.mu.Lock()
		p.keyword = append(p.keyword, principals)
		p.mu.Unlock()
	}
	return p.rebuildProjection.Search(ctx, routes, scope, q)
}

// A hybrid search over a Corpus without vectors falls back to keywords for
// it once per healthy space the ranker queries. Under enforced visibility the
// identical fallback must still be asked once per search, under the caller's
// principals, never shared with another search or another filter.
func TestEnforcedFallbackDedupe(t *testing.T) {
	for _, tc := range []struct {
		name        string
		otherFilter bool
		want        int
	}{
		{name: "identical fallbacks share one query", want: 1},
		{name: "distinct filters keep their own query", otherFilter: true, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			healthy := pluginGeneration("healthy-generation", true, "space", "example.large@1")
			healthy.Spaces[1].Role = content.SpaceServed
			routes := spaceRouting{"healthy": healthy, "rebuilding": pluginGeneration("rebuilt-generation", true, "example.small@1")}
			missing := map[string]bool{"rebuilding": true}
			projection := &principalProjection{rebuildProjection: &rebuildProjection{missing: missing}}
			s := service(&projection.fakeProjection, &fakeEmbeddings{})
			s.Projection, s.Routing = projection, routes
			s.Registry = rebuildingRegistry{routing: routes, missing: missing}
			s.Spaces = &pluginEncoder{}
			s.Ranker = &scriptedRanker{answer: func(ctx context.Context, q plugins.SearchRequest) ([]byte, error) {
				if q.Round != 1 {
					return passthrough(ctx, q)
				}
				requests := []any{}
				for _, space := range q.Spaces {
					if space.Role == content.SpaceServed {
						r := map[string]any{"primitive": "hybrid", "space": space.ID, "query_text": q.Query.Text, "k": q.Limit}
						if tc.otherFilter && len(requests) > 0 {
							r["filter"] = map[string]any{"source_namespaces": []string{"feed-a"}}
						}
						requests = append(requests, r)
					}
				}
				return answer(map[string]any{"requests": requests})
			}}
			q := retrieval.Request{Query: "lanterne", CorpusIDs: []string{"healthy", "rebuilding"}}
			for search, principal := range []string{"user:first", "user:second"} {
				ctx := visibility.WithPrincipals(t.Context(), []string{principal})
				result, err := s.Search(ctx, searchScope, q)
				if err != nil || len(result.Hits) != 2 {
					t.Fatalf("search %d: %d hits, error %v; want healthy vectors and fallback keywords", search, len(result.Hits), err)
				}
				projection.mu.Lock()
				queries := slices.Clone(projection.keyword)
				projection.keyword = nil
				projection.mu.Unlock()
				if len(queries) != tc.want {
					t.Fatalf("search %d issued %d keyword fallback queries, want %d", search, len(queries), tc.want)
				}
				for _, principals := range queries {
					if !slices.Equal(principals, []string{principal}) {
						t.Fatalf("search %d keyword fallback ran under principals %v, want [%s]", search, principals, principal)
					}
				}
			}
		})
	}

	// Request 0 waits for the fallback request 2 leads; request 1 then fails
	// and cancels request 2. Request 0 must ask again rather than inherit that
	// cancellation, so request 1's error is the search's, as when each request
	// asked on its own. Request 0's query encoding waits until request 2's
	// keyword query is in flight, so request 2 leads on every schedule.
	t.Run("a canceled leader does not decide the error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			healthy := pluginGeneration("healthy-generation", true, "space", "example.large@1")
			healthy.Spaces[1].Role = content.SpaceServed
			routes := spaceRouting{"healthy": healthy, "rebuilding": pluginGeneration("rebuilt-generation", true, "example.small@1")}
			missing := map[string]bool{"rebuilding": true}
			s := service(&fakeProjection{}, &fakeEmbeddings{})
			keywords := &stallingKeywords{rebuildProjection: &rebuildProjection{missing: missing}, stalled: make(chan struct{})}
			s.Projection = keywords
			s.Embedder = embedAfter{ready: keywords.stalled}
			s.Routing, s.Registry = routes, rebuildingRegistry{routing: routes, missing: missing}
			s.Spaces = slowRefusal{}
			s.Ranker = &wideRanker{scriptedRanker{answer: func(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
				return answer(map[string]any{"requests": []any{
					map[string]any{"primitive": "hybrid", "space": "space", "query_text": q.Query.Text, "k": q.Limit},
					map[string]any{"primitive": "near_vector", "space": "example.large@1", "query_text": "refused", "k": q.Limit},
					map[string]any{"primitive": "hybrid", "space": "example.large@1", "query_text": q.Query.Text, "k": q.Limit},
				}})
			}}}
			ctx := visibility.WithPrincipals(t.Context(), []string{"user:first"})
			_, err := s.Search(ctx, searchScope, retrieval.Request{Query: "lanterne", CorpusIDs: []string{"healthy", "rebuilding"}})
			if !errors.Is(err, retrieval.ErrQueryTooLong) {
				t.Fatalf("search error %v, want request 1's ErrQueryTooLong", err)
			}
		})
	})
}

// wideRanker is a scriptedRanker that may ask three candidate requests a round.
type wideRanker struct{ scriptedRanker }

func (r *wideRanker) Manifest() *plugins.Manifest {
	m := r.scriptedRanker.Manifest()
	m.Contributions.Retrieval.Limits.MaxRequests = 3
	return m
}

// slowRefusal encodes the example spaces at once, but refuses the query
// "refused" as too long after 1 ms.
type slowRefusal struct{}

func (slowRefusal) Owns(space string) bool {
	return space == "example.small@1" || space == "example.large@1"
}
func (slowRefusal) EncodeQuery(_ context.Context, _, _, query string) ([]float32, error) {
	if query == "refused" {
		time.Sleep(time.Millisecond)
		return nil, retrieval.ErrQueryTooLong
	}
	return []float32{0.5, 0.5}, nil
}

// embedAfter is the built-in space's encoder, answering once ready closes.
type embedAfter struct {
	fakeEmbedder
	ready <-chan struct{}
}

func (e embedAfter) Embed(ctx context.Context, text string) ([]float32, error) {
	select {
	case <-e.ready:
		return e.fakeEmbedder.Embed(ctx, text)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// stallingKeywords answers vectors of the served space after 0.5 ms, and
// stalls its first keyword query until that query is canceled, closing
// stalled once that query is in flight.
type stallingKeywords struct {
	*rebuildProjection
	keywordQueries atomic.Int64
	stalled        chan struct{}
}

func (p *stallingKeywords) Search(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	switch {
	case q.Mode == "lexical" && p.keywordQueries.Add(1) == 1:
		close(p.stalled)
		<-ctx.Done()
		return nil, ctx.Err()
	case q.Mode != "lexical" && q.Space == "space":
		time.Sleep(time.Millisecond / 2)
	}
	return p.rebuildProjection.Search(ctx, routes, scope, q)
}

// quietRanker is passthrough without a transcript, so a benchmark's memory
// stays flat.
type quietRanker struct{ scriptedRanker }

func (*quietRanker) Round(ctx context.Context, q plugins.SearchRequest) ([]byte, error) {
	return passthrough(ctx, q)
}

// BenchmarkOrchestration measures a search's control plane (authorization,
// routing and space coverage per Corpus) with no and with 2 ms of latency per
// storage read, cold and with the api's coverage cache warm. Benchmarks run
// outside the unit lane, so the latency is real.
func BenchmarkOrchestration(b *testing.B) {
	for _, latency := range []time.Duration{0, 2 * time.Millisecond} {
		for _, n := range []int{1, 4, 16} {
			for _, warm := range []bool{false, true} {
				b.Run(fmt.Sprintf("latency=%v/corpora=%d/warm=%v", latency, n, warm), func(b *testing.B) {
					benchmarkOrchestration(b, latency, n, warm)
				})
			}
		}
	}
}

func benchmarkOrchestration(b *testing.B, latency time.Duration, n int, warm bool) {
	cp := &latentControlPlane{}
	if latency > 0 {
		cp.delay = func(string) time.Duration { return latency }
	}
	s := controlPlaneService(cp, nil)
	s.Ranker = &quietRanker{}
	q := retrieval.Request{Query: "lanterne", CorpusIDs: corpusIDs(n)}
	if warm {
		s.Coverage = &retrieval.CoverageCache{TTL: time.Hour}
		if _, err := s.Search(context.Background(), searchScope, q); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Search(context.Background(), searchScope, q); err != nil {
			b.Fatal(err)
		}
	}
}

func (slowRefusal) EncodeImageQuery(context.Context, string, string, string) ([]float32, error) {
	return nil, content.ErrInvalid
}

type searchRoutingBatch struct {
	retrieval.Routing
	read func(context.Context, corpus.Scope, []string) ([]content.Generation, []error, error)
}

func (b searchRoutingBatch) AuthorizeAndRoute(ctx context.Context, scope corpus.Scope, ids []string) ([]content.Generation, []error, error) {
	return b.read(ctx, scope, ids)
}

func TestSearchBatchRoutingErrorContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"forbidden", corpus.ErrForbidden, corpus.ErrForbidden},
		{"archived", corpus.ErrArchived, corpus.ErrArchived},
		{"storage", errors.New("storage error"), retrieval.ErrUnavailable},
		{"context", context.DeadlineExceeded, retrieval.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranker := &scriptedRanker{answer: passthrough}
			s := controlPlaneService(&latentControlPlane{}, ranker)
			s.Routing = searchRoutingBatch{read: func(context.Context, corpus.Scope, []string) ([]content.Generation, []error, error) {
				return nil, nil, tc.err
			}}
			_, err := s.Search(t.Context(), searchScope, retrieval.Request{Query: "harbor", CorpusIDs: []string{"c1"}})
			if err != tc.want || len(ranker.sent) != 0 {
				t.Fatalf("Search returned %v and called the ranker %d times, want %v and zero calls", err, len(ranker.sent), tc.want)
			}
		})
	}
}

type attachmentBenchmarkRepository struct{ richBaseline }

func (r *attachmentBenchmarkRepository) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	hits, err := r.richBaseline.Hydrate(ctx, scope, cs)
	for i, hit := range hits {
		if hit.Segment.ID == "seg-deep" {
			hit.Segment.Derivation.Modality = content.ModalityImage
			hit.Media = &content.HitMedia{PartKey: "image", MediaType: "image/jpeg", ThumbnailObjectKey: "thumbnail"}
			hits[i] = hit
		}
	}
	return hits, err
}

func (r *attachmentBenchmarkRepository) LeadSegments(ctx context.Context, org string, refs []content.LeadSegmentRef) (map[string]string, error) {
	timer := time.NewTimer(20 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return r.richBaseline.LeadSegments(ctx, org, refs)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type attachmentBenchmarkReader struct{ reads atomic.Int64 }

func (r *attachmentBenchmarkReader) ReadThumbnail(ctx context.Context, _ string, _ int64) ([]byte, error) {
	r.reads.Add(1)
	timer := time.NewTimer(15 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return []byte{0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 'J', 'F', 'I', 'F', 0}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type attachmentBenchmarkRanker struct{ richRanker }

func (*attachmentBenchmarkRanker) Round(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
	if q.Round == 1 {
		return []byte(`{"requests":[{"primitive":"bm25","query_text":"harbour","k":1,"include_lead":true,"thumbnails":1},{"primitive":"bm25","query_text":"dockers","k":1,"thumbnails":1}]}`), nil
	}
	if len(q.Served) != 2 || len(q.Served[0].Candidates) != 1 || len(q.Served[1].Candidates) != 1 {
		return nil, fmt.Errorf("expected one candidate from each of two legs, got %+v", q.Served)
	}
	first, second := q.Served[0].Candidates[0], q.Served[1].Candidates[0]
	if first.LeadPassage != richLeadText || second.LeadPassage != "" || first.Thumbnail == nil || second.Thumbnail == nil {
		return nil, fmt.Errorf("expected thumbnails on both legs and a lead only on the first, got %+v and %+v", first, second)
	}
	return []byte(`{"ranking":{"hits":[{"segment_id":"seg-deep","score":0.9}]}}`), nil
}

func attachmentSearch() (retrieval.Service, retrieval.Request, *attachmentBenchmarkReader) {
	gen := pluginGeneration("gen-attachments", true, "space")
	reader := &attachmentBenchmarkReader{}
	s := retrieval.Service{
		Routing: spaceRouting{"corpus": gen},
		Projection: &spaceProjection{bySpace: map[string][]content.Candidate{
			"": {{SegmentID: "seg-deep", GenerationID: gen.ID, Score: 0.9}},
		}},
		Ranker:         &attachmentBenchmarkRanker{richRanker{id: "example.attachments", apiRange: ">=0.24.0 <0.25.0"}},
		Content:        content.Service{Baseline: &attachmentBenchmarkRepository{}, Blobs: richBlobs{}},
		ThumbnailBytes: reader,
	}
	q := retrieval.Request{Query: "harbour", CorpusIDs: []string{"corpus"}, Profile: "default", Mode: "lexical", Limit: 1}
	return s, q, reader
}

func TestRoundAttachmentOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, q, reader := attachmentSearch()
		res, err := s.Search(t.Context(), searchScope, q)
		if err != nil || len(res.Hits) != 1 {
			t.Fatalf("search returned %d hits, err = %v", len(res.Hits), err)
		}
		if got := reader.reads.Load(); got != 1 {
			t.Fatalf("thumbnail reads = %d, want one for the shared key", got)
		}
		if got := res.Usage.Phases.Hydration; got != 20*time.Millisecond {
			t.Fatalf("hydration = %v, want only the 20 ms lead lookup on the critical path", got)
		}
	})
}

type blockedAttachmentReader struct{ started, done chan struct{} }

func (r blockedAttachmentReader) ReadThumbnail(ctx context.Context, _ string, _ int64) ([]byte, error) {
	close(r.started)
	defer close(r.done)
	<-ctx.Done()
	return nil, ctx.Err()
}

type failingAttachmentLead struct {
	attachmentBenchmarkRepository
	thumbnailStarted <-chan struct{}
}

func (r *failingAttachmentLead) LeadSegments(ctx context.Context, _ string, _ []content.LeadSegmentRef) (map[string]string, error) {
	select {
	case <-r.thumbnailStarted:
		return nil, errors.New("lead lookup failed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRoundAttachmentJoinsThumbnailOnLeadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, q, _ := attachmentSearch()
		reader := blockedAttachmentReader{started: make(chan struct{}), done: make(chan struct{})}
		s.ThumbnailBytes = reader
		s.Content.Baseline = &failingAttachmentLead{thumbnailStarted: reader.started}
		if _, err := s.Search(t.Context(), searchScope, q); !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("search error = %v, want unavailable from lead lookup", err)
		}
		select {
		case <-reader.done:
		default:
			t.Fatal("search returned before the canceled thumbnail read exited")
		}
	})
}

// BenchmarkRoundAttachmentOverlap models a 20 ms lead lookup and 15 ms
// object reads when two legs request the same cold thumbnail.
func BenchmarkRoundAttachmentOverlap(b *testing.B) {
	s, q, reader := attachmentSearch()
	if _, err := s.Search(b.Context(), searchScope, q); err != nil {
		b.Fatal(err)
	}
	reader.reads.Store(0)
	var samples []time.Duration
	for b.Loop() {
		start := time.Now()
		result, err := s.Search(b.Context(), searchScope, q)
		samples = append(samples, time.Since(start))
		if err != nil || len(result.Hits) != 1 {
			b.Fatalf("search returned %d hits, err = %v", len(result.Hits), err)
		}
	}
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(len(samples)-1)/2])/float64(time.Millisecond), "p50-ms")
	b.ReportMetric(float64(samples[(95*len(samples)+99)/100-1])/float64(time.Millisecond), "p95-ms")
	b.ReportMetric(float64(reader.reads.Load())/float64(b.N), "thumbnail-reads/op")
}
