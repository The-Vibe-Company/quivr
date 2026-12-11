package retrieval_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// latentFallbackProjection answers like rebuildProjection after a fixed
// index latency per query, and can fail its vector queries.
type latentFallbackProjection struct {
	*rebuildProjection
	latency   time.Duration
	vectorErr error
}

func (p *latentFallbackProjection) Search(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	timer := time.NewTimer(p.latency)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if q.Mode != "lexical" && p.vectorErr != nil {
		return nil, p.vectorErr
	}
	return p.rebuildProjection.Search(ctx, routes, scope, q)
}

// mixedCorporaService searches a Corpus serving the ranker's space beside one
// without vectors, whose keyword fallback the same hybrid leg asks.
func mixedCorporaService(p *latentFallbackProjection) retrieval.Service {
	healthy := pluginGeneration("healthy-generation", true, "space", "example.large@1")
	healthy.Spaces[1].Role = content.SpaceServed
	routes := spaceRouting{"healthy": healthy, "rebuilding": pluginGeneration("rebuilt-generation", true, "example.small@1")}
	s := service(&p.fakeProjection)
	s.Projection, s.Routing = p, routes
	s.Registry = rebuildingRegistry{routing: routes, missing: p.missing}
	s.Spaces = &pluginEncoder{}
	s.Ranker = &scriptedRanker{answer: passthrough}
	return s
}

var mixedCorporaQuery = retrieval.Request{Query: "lanterne", Mode: "hybrid", CorpusIDs: []string{"healthy", "rebuilding"}}

// A hybrid leg over Corpora that do and do not serve its space asks the vector
// index and the keyword fallback at once: with 10 ms per index query it pays
// one round trip, not two, and serves the same hits. A vector failure is still
// the search's error and stops the keyword request it no longer needs.
func TestKeywordFallbackRunsBesideVectorSearch(t *testing.T) {
	const latency = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		p := &latentFallbackProjection{rebuildProjection: &rebuildProjection{missing: map[string]bool{"rebuilding": true}}, latency: latency}
		started := time.Now()
		out, err := mixedCorporaService(p).Search(t.Context(), searchScope, mixedCorporaQuery)
		elapsed := time.Since(started)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, h := range out.Hits {
			got = append(got, h.Segment.ID)
		}
		if want := []string{"keyword", "vec-healthy"}; !slices.Equal(got, want) {
			t.Fatalf("hits %v, want %v", got, want)
		}
		if elapsed > latency {
			t.Fatalf("vector search and keyword fallback took %v at %v each, want one round trip", elapsed, latency)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		refused := errors.New("vector index unavailable")
		p := &latentFallbackProjection{rebuildProjection: &rebuildProjection{missing: map[string]bool{"rebuilding": true}}, latency: latency, vectorErr: refused}
		if _, err := mixedCorporaService(p).Search(t.Context(), searchScope, mixedCorporaQuery); !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("search error %v, want the vector failure as unavailable", err)
		}
	})
}

// latentBaseline is fakeBaseline answering each lookup after latency and
// counting the candidates it is asked for.
type latentBaseline struct {
	fakeBaseline
	latency time.Duration
	asked   *atomic.Int64
}

func (b latentBaseline) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	b.asked.Add(int64(len(cs)))
	time.Sleep(b.latency)
	return b.fakeBaseline.Hydrate(ctx, scope, cs)
}

// rerequest asks the same keyword candidates in its first two rounds and
// ranks the last ones served.
func rerequest(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
	if q.Round <= 2 {
		return answer(map[string]any{"requests": []any{map[string]any{"primitive": "bm25", "query_text": q.Query.Text, "k": q.Limit}}})
	}
	hits := []any{}
	for _, c := range q.Served[len(q.Served)-1].Candidates {
		hits = append(hits, map[string]any{"segment_id": c.SegmentID, "score": c.Score})
	}
	return answer(map[string]any{"ranking": map[string]any{"hits": hits}})
}

func absentCandidatesService(latency time.Duration, asked, lookups *atomic.Int64) retrieval.Service {
	p := &fakeProjection{}
	for i := range 20 {
		p.candidates = append(p.candidates, content.Candidate{SegmentID: "stale-" + strconv.Itoa(i), GenerationID: "gen"})
	}
	for i := range 10 {
		p.candidates = append(p.candidates, content.Candidate{SegmentID: "segment-" + strconv.Itoa(i), GenerationID: "gen"})
	}
	s := service(p)
	s.Hydrator.Baseline = latentBaseline{fakeBaseline: fakeBaseline{lookups: lookups}, latency: latency, asked: asked}
	s.Ranker = &scriptedRanker{answer: rerequest}
	return s
}

// Candidates found absent (no longer current) are not looked up again by a
// later round of the same search: the second round is served from the
// hydration cache without a storage round trip, with the same hits.
func TestAbsentCandidatesAreNotHydratedAgain(t *testing.T) {
	asked, lookups := &atomic.Int64{}, &atomic.Int64{}
	out, err := absentCandidatesService(0, asked, lookups).Search(t.Context(), searchScope, retrieval.Request{Query: "lanterne", Mode: "lexical", Limit: 10, CorpusIDs: []string{"corpus"}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range out.Hits {
		got = append(got, h.Segment.ID)
	}
	var want []string
	for i := range 10 {
		want = append(want, "segment-"+strconv.Itoa(i))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("hits %v, want %v", got, want)
	}
	// Round 1 reads its 10-candidate wave and the next 20 (absent 20, live 10)
	// once, and the transcript recheck its 10 served hits; round 2 finds every
	// candidate cached, present or absent. Without the absent cache round 2
	// read its 20 absent candidates again, in two more lookups.
	if n, l := asked.Load(), lookups.Load(); n != 40 || l != 3 {
		t.Fatalf("hydration asked for %d candidates in %d lookups, want 40 in 3", n, l)
	}
}

// BenchmarkHybridKeywordFallback is one hybrid search over a Corpus serving
// the ranker's space and one without vectors, at 20 ms per index query.
func BenchmarkHybridKeywordFallback(b *testing.B) {
	p := &latentFallbackProjection{rebuildProjection: &rebuildProjection{missing: map[string]bool{"rebuilding": true}}, latency: 20 * time.Millisecond}
	s := mixedCorporaService(p)
	for b.Loop() {
		if _, err := s.Search(b.Context(), searchScope, mixedCorporaQuery); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Milliseconds())/float64(b.N), "ms/search")
}

// BenchmarkAbsentRehydration is a two-round search whose second round
// re-asks candidates, two thirds of them absent, at 20 ms per lookup.
func BenchmarkAbsentRehydration(b *testing.B) {
	asked, lookups := &atomic.Int64{}, &atomic.Int64{}
	s := absentCandidatesService(20*time.Millisecond, asked, lookups)
	q := retrieval.Request{Query: "lanterne", Mode: "lexical", Limit: 10, CorpusIDs: []string{"corpus"}}
	for b.Loop() {
		if _, err := s.Search(b.Context(), searchScope, q); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Milliseconds())/float64(b.N), "ms/search")
	b.ReportMetric(float64(lookups.Load())/float64(b.N), "lookups/search")
}
