package retrieval_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

type modalityOmitPerfRoundResolver struct {
	mu           sync.Mutex
	cached       map[string]content.CorpusModalityState
	live         map[string]content.CorpusModalityState
	currentCalls atomic.Int32
}

func (r *modalityOmitPerfRoundResolver) CorpusModalities(_ context.Context, _, corpusID string) (content.CorpusModalityState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cached[corpusID], nil
}

func (r *modalityOmitPerfRoundResolver) CorpusModalitiesCurrent(_ context.Context, _ string, expected map[string]uint8) (bool, error) {
	r.currentCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	for cid, reqMask := range expected {
		st := r.live[cid]
		if !st.Known || !content.ModalityMaskCovers(reqMask, st.Mask) {
			r.cached[cid] = st
			return false, nil
		}
	}
	return true, nil
}

func (r *modalityOmitPerfRoundResolver) addImage(corpusID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.live[corpusID]
	st.Mask |= content.ModalityMaskImage
	st.Known = true
	r.live[corpusID] = st
}

// Verifies that a 2-leg hybrid round (bm25 + near_vector) with modalities:["text"]
// batches its modality fence into ONE CorpusModalitiesCurrent call, and when a
// second modality is ingested mid-round, BOTH legs discard unfiltered candidates
// and retry with explicit modality filters enforced.
func TestModalityOmitPerfRoundDeferralAndSecondModalityRetry(t *testing.T) {
	for _, enforced := range []bool{false, true} {
		for _, ingestedImage := range []bool{false, true} {
			name := fmt.Sprintf("enforced=%t/ingested_image=%t", enforced, ingestedImage)
			t.Run(name, func(t *testing.T) {
				res := &modalityOmitPerfRoundResolver{
					cached: map[string]content.CorpusModalityState{
						"corpus": {Mask: content.ModalityMaskText, Known: true},
					},
					live: map[string]content.CorpusModalityState{
						"corpus": {Mask: content.ModalityMaskText, Known: true},
					},
				}
				vis := &wavePolicy{}
				var (
					legCount     atomic.Int32
					ready        = make(chan struct{})
					mu           sync.Mutex
					queries      []string
					filteredHits int
				)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1/schema/Shared":
						fmt.Fprint(w, `{"properties":[{"name":"recordAcl"},{"name":"recordAclRestricted"},{"name":"modality"},{"name":"modalities"},{"name":"regionLabel"}]}`)
					case "/v1/graphql":
						bodyBytes, _ := io.ReadAll(r.Body)
						body := string(bodyBytes)
						mu.Lock()
						queries = append(queries, body)
						hasMod := strings.Contains(body, `\"modality\"`) || strings.Contains(body, `"modality"`)
						if hasMod {
							filteredHits++
						}
						mu.Unlock()
						n := legCount.Add(1)
						if n == 2 {
							if ingestedImage {
								res.addImage("corpus")
							}
							close(ready)
						}
						if n <= 2 {
							select {
							case <-ready:
							case <-r.Context().Done():
								return
							}
						}
						fmt.Fprint(w, `{"data":{"Get":{"Shared":[{"segmentId":"one","generationId":"gen","_additional":{"score":"1","distance":0.1}}]}}}`)
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				index := weaviate.New(server.URL)
				index.Visibility = vis
				index.Modalities = res

				s := service(nil)
				s.Projection = retrieval.MetadataProjection{Projection: index}
				ranker := &scriptedRanker{answer: fusion}
				s.Ranker = ranker

				ctx := t.Context()
				if enforced {
					ctx = visibility.WithPrincipals(ctx, []string{"role:reader"})
				}
				result, err := s.Search(ctx, searchScope, retrieval.Request{
					Query:      "example",
					CorpusIDs:  []string{"corpus"},
					Modalities: []string{"text"},
				})
				if err != nil {
					t.Fatalf("Search failed: %v", err)
				}
				if len(result.Hits) != 1 {
					t.Fatalf("hits = %d, want 1", len(result.Hits))
				}
				// Round-level deferral: only ONE batched CorpusModalitiesCurrent check for both legs!
				if got := res.currentCalls.Load(); got != 1 {
					t.Fatalf("CorpusModalitiesCurrent calls = %d, want 1 (batched across both legs)", got)
				}
				if !ingestedImage {
					if legCount.Load() != 2 {
						t.Fatalf("Weaviate calls = %d, want 2 (no retry on healthy text-only round)", legCount.Load())
					}
					if filteredHits != 0 {
						t.Fatalf("expected both legs to omit modality filter, got %d filtered queries: %v", filteredHits, queries)
					}
					if enforced && vis.checks.Load() != 1 {
						t.Fatalf("Visibility.Current calls = %d, want 1", vis.checks.Load())
					}
				} else {
					if legCount.Load() != 4 {
						t.Fatalf("Weaviate calls = %d, want 4 (2 unfiltered attempt 0 + 2 filtered retry attempt 1)", legCount.Load())
					}
					if filteredHits != 2 {
						t.Fatalf("expected retry to enforce modality filter on both legs (2 filtered), got %d: %v", filteredHits, queries)
					}
				}
			})
		}
	}
}

type modalityOmitPerfLeakProjection struct {
	content.ProjectionWriter
}

func (modalityOmitPerfLeakProjection) Search(ctx context.Context, _ []retrieval.Route, _ corpus.Scope, _ retrieval.Request) ([]content.Candidate, error) {
	// Simulate an omitted-filter search returning an image segment that committed
	// in the narrow window between post-search fence and hydration.
	retrieval.NoteModalityOmitted(ctx)
	return []content.Candidate{
		{SegmentID: "img-seg-1", GenerationID: "gen", Score: 0.99},
		{SegmentID: "txt-seg-1", GenerationID: "gen", Score: 0.50},
	}, nil
}

// Two vector spaces share a keyword fallback for the rebuilding Corpus.
// Only the lexical lookup omits its filter, so every consumer must inherit
// its check. A rejected lookup must also stay discarded in later rounds.
func TestSharedKeywordFallbackKeepsModalityChecks(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		changed, resolverPanics bool
		wantForced              int32
	}{
		{name: "stable"},
		{name: "new modality", changed: true, wantForced: 1},
		{name: "resolver panics", resolverPanics: true, wantForced: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			healthy := pluginGeneration("healthy", true, "space", "example.large@1")
			healthy.Spaces[1].Role = content.SpaceServed
			rebuilding := pluginGeneration("gen", true, "example.small@1")
			healthy.ModalityProjected, rebuilding.ModalityProjected = true, true
			routes := spaceRouting{"healthy": healthy, "rebuilding": rebuilding}
			p := &sharedKeywordProjection{changed: tc.changed, resolverPanics: tc.resolverPanics}
			s := service(nil)
			s.Routing, s.Projection, s.Spaces = routes, p, &pluginEncoder{}
			s.Registry = rebuildingRegistry{routing: routes, missing: map[string]bool{"rebuilding": true}}
			s.Hydrator.Baseline = multimodalBaseline{}
			ranker := &scriptedRanker{answer: func(ctx context.Context, req plugins.SearchRequest) ([]byte, error) {
				if req.Round == 3 {
					return passthrough(ctx, req)
				}
				spaces := []string{"space", "example.large@1"}
				if req.Round == 2 {
					spaces = spaces[:1]
				}
				var asks []plugins.CandidateRequest
				for _, space := range spaces {
					asks = append(asks, plugins.CandidateRequest{Primitive: plugins.PrimitiveHybrid, Space: space, QueryText: req.Query.Text, K: 2})
				}
				return answer(map[string]any{"requests": asks})
			}}
			s.Ranker = ranker
			q := mixedCorporaQuery
			q.Modalities = []string{"text"}
			_, err := s.Search(t.Context(), searchScope, q)
			if err != nil {
				t.Fatal(err)
			}
			if len(ranker.sent) != 3 {
				t.Fatalf("got %d rounds, want 3", len(ranker.sent))
			}
			served := ranker.sent[2].Served
			if len(served) != 3 || p.ordinary.Load() != 1 || p.forced.Load() != tc.wantForced {
				t.Fatalf("served %d requests, keyword lookups %d ordinary, %d forced", len(served), p.ordinary.Load(), p.forced.Load())
			}
			for i, leg := range served {
				if len(leg.Candidates) != 1 || leg.Candidates[0].SegmentID != "txt-seg-1" {
					t.Errorf("request %d received stale or non-text candidates: %+v", i, leg.Candidates)
				}
			}
		})
	}
}

type sharedKeywordProjection struct {
	content.CorpusModalityResolver
	changed          bool
	resolverPanics   bool
	ordinary, forced atomic.Int32
}

func (p *sharedKeywordProjection) ModalityResolver() content.CorpusModalityResolver {
	if p.resolverPanics {
		panic("resolver unavailable")
	}
	return p
}
func (p *sharedKeywordProjection) CorpusModalitiesCurrent(context.Context, string, map[string]uint8) (bool, error) {
	return !p.changed, nil
}
func (p *sharedKeywordProjection) Search(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if q.Mode != "lexical" {
		return nil, nil
	}
	if retrieval.ForceModalityFilter(ctx) {
		p.forced.Add(1)
		return []content.Candidate{{SegmentID: "txt-seg-1", GenerationID: "gen", Score: 1}}, nil
	}
	p.ordinary.Add(1)
	retrieval.DeferRoundModality(ctx, p, scope.Organization, map[string]uint8{"rebuilding": content.ModalityMaskText})
	if p.changed || p.resolverPanics {
		retrieval.NoteModalityOmitted(ctx)
		return []content.Candidate{{SegmentID: "old", GenerationID: "gen", Score: 1}}, nil
	}
	return (modalityOmitPerfLeakProjection{}).Search(ctx, routes, scope, q)
}

type modalityOmitPerfTargetedEncoder struct {
	mu      sync.Mutex
	targets [][]string
}

func (e *modalityOmitPerfTargetedEncoder) Owns(space string) bool { return space == "space" }

func (e *modalityOmitPerfTargetedEncoder) EncodeQuery(_ context.Context, _, _, _ string) ([]float32, error) {
	return []float32{1, 0}, nil
}

func (e *modalityOmitPerfTargetedEncoder) EncodeImageQuery(context.Context, string, string, string) ([]float32, error) {
	return []float32{1, 0}, nil
}

func (e *modalityOmitPerfTargetedEncoder) EncodeTargetedQuery(_ context.Context, _, _, _ string, targets []string) ([]float32, error) {
	e.mu.Lock()
	e.targets = append(e.targets, slices.Clone(targets))
	e.mu.Unlock()
	return []float32{1, 0}, nil
}

// Verifies hydration defense-in-depth drops any wrong-modality candidate when a
// leg omitted its Weaviate modality filter, and targeted query encoding still
// receives TargetModalities.
func TestModalityOmitPerfHydrationGuardAndTargetedEncoding(t *testing.T) {
	encoder := &modalityOmitPerfTargetedEncoder{}
	manifest := &plugins.Manifest{
		ID:            "test.retrieve",
		Version:       "0.1.0",
		Compatibility: plugins.Compatibility{Engine: ">=0.1.0 <0.3.0", PluginAPI: ">=0.24.0 <0.25.0"},
		Contributions: plugins.Contributions{
			Retrieval: &plugins.Retrieval{
				Profiles: map[string]plugins.RetrievalProfile{
					"default": {Description: "d", MaxLatencyMS: 1000, MaxCostCents: 1},
				},
				Limits: plugins.RetrievalLimits{MaxRounds: 2, MaxRequests: 2, MaxCandidates: 20},
			},
		},
	}
	var servedIDs []string
	ranker := &modalityOmitPerfRanker{
		manifest: manifest,
		round: func(req plugins.SearchRequest) []byte {
			if len(req.Served) == 0 {
				return []byte(`{"requests":[{"primitive":"near_vector","space":"space","query_text":"harbour","k":5,"filter":{"modalities":["text"]}}]}`)
			}
			for _, c := range req.Served[0].Candidates {
				servedIDs = append(servedIDs, c.SegmentID)
			}
			hits := make([]map[string]any, 0, len(req.Served[0].Candidates))
			for _, c := range req.Served[0].Candidates {
				hits = append(hits, map[string]any{"segment_id": c.SegmentID, "score": c.Score})
			}
			raw, _ := json.Marshal(map[string]any{"ranking": map[string]any{"hits": hits}})
			return raw
		},
	}

	svc := retrieval.Service{
		Spaces:     encoder,
		Registry:   modalityOmitPerfRegistry{},
		Routing:    fakeRouting{},
		Projection: modalityOmitPerfLeakProjection{},
		Ranker:     ranker,
		Hydrator:   content.Hydrator{Baseline: multimodalBaseline{}, Blobs: fakeBlobs{}},
	}
	res, err := svc.Search(t.Context(), searchScope, retrieval.Request{
		Query:      "harbour",
		Mode:       "semantic",
		CorpusIDs:  []string{"corpus"},
		Modalities: []string{"text"},
		Limit:      5,
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if !slices.Equal(servedIDs, []string{"txt-seg-1"}) {
		t.Fatalf("ranker received candidates %v, want only [txt-seg-1] (wrong-modality img-seg-1 must be dropped)", servedIDs)
	}
	if len(res.Hits) != 1 || res.Hits[0].Segment.ID != "txt-seg-1" {
		t.Fatalf("hits = %+v, want only txt-seg-1", res.Hits)
	}
	if len(encoder.targets) != 1 || !slices.Equal(encoder.targets[0], []string{"text"}) {
		t.Fatalf("EncodeTargetedQuery targets = %v, want [[text]]", encoder.targets)
	}
}

type modalityOmitPerfRegistry struct{}

func (modalityOmitPerfRegistry) VectorSpaces(context.Context, string, string) (content.Generation, []content.SpaceCoverage, int64, error) {
	serving := int64(2)
	sp := content.SpaceCoverage{
		GenerationRole:  content.SpaceServed,
		OwnerPluginID:   "core.ingest",
		Segments:        2,
		ServingSegments: &serving,
	}
	sp.ID = "space"
	sp.Model = "example/e5"
	sp.Metric = "cosine"
	sp.Indexes = []string{"text"}
	sp.QueryModalities = []string{"text"}
	sp.VectorSpace.Dimensions = 2
	return content.Generation{}, []content.SpaceCoverage{sp}, 2, nil
}

type modalityOmitPerfRanker struct {
	manifest *plugins.Manifest
	round    func(plugins.SearchRequest) []byte
}

func (r *modalityOmitPerfRanker) Manifest() *plugins.Manifest    { return r.manifest }
func (r *modalityOmitPerfRanker) Configuration() json.RawMessage { return nil }
func (r *modalityOmitPerfRanker) Round(_ context.Context, req plugins.SearchRequest) ([]byte, error) {
	return r.round(req), nil
}
