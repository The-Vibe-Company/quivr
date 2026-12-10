package weaviate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
)

type modalityOmitPerfResolver struct {
	mu           sync.Mutex
	states       map[string]content.CorpusModalityState
	liveStates   map[string]content.CorpusModalityState
	err          error
	currentErr   error
	lookups      atomic.Int32
	currentCalls atomic.Int32
	observed     []string
	onCurrent    func()
}

func modalityOmitPerfNewResolver(states map[string]content.CorpusModalityState) *modalityOmitPerfResolver {
	copied := make(map[string]content.CorpusModalityState, len(states))
	for k, v := range states {
		copied[k] = v
	}
	return &modalityOmitPerfResolver{states: copied}
}

func (r *modalityOmitPerfResolver) CorpusModalities(_ context.Context, _, corpusID string) (content.CorpusModalityState, error) {
	r.lookups.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return content.CorpusModalityState{}, r.err
	}
	return r.states[corpusID], nil
}

func (r *modalityOmitPerfResolver) CorpusModalitiesCurrent(_ context.Context, _ string, expected map[string]uint8) (bool, error) {
	r.currentCalls.Add(1)
	if r.onCurrent != nil {
		r.onCurrent()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.currentErr != nil {
		return false, r.currentErr
	}
	src := r.liveStates
	if src == nil {
		src = r.states
	}
	for cid, reqMask := range expected {
		st := src[cid]
		if !st.Known || !content.ModalityMaskCovers(reqMask, st.Mask) {
			r.states[cid] = st
			return false, nil
		}
	}
	return true, nil
}

func (r *modalityOmitPerfResolver) ObserveCorpusModalities(_, corpusID string, mask uint8) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observed = append(r.observed, corpusID)
	cur := r.states[corpusID]
	if !cur.Known || (cur.Mask&mask) != mask {
		cur.Mask |= mask
		r.states[corpusID] = cur
		if r.liveStates != nil {
			live := r.liveStates[corpusID]
			live.Mask |= mask
			r.liveStates[corpusID] = live
		}
	}
}

type modalityOmitPerfVisibility struct {
	mu      sync.Mutex
	sources visibility.Sources
	current bool
	checks  atomic.Int32
}

func (v *modalityOmitPerfVisibility) Sources(_ context.Context, _, _ string, _ []string) (visibility.Sources, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.sources, nil
}

func (v *modalityOmitPerfVisibility) Current(_ context.Context, _ string, _ map[string]int64) (bool, error) {
	v.checks.Add(1)
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.current, nil
}

func (v *modalityOmitPerfVisibility) SourceVersions(context.Context, string, string, []string, int) ([]string, error) {
	return nil, nil
}

func modalityOmitPerfFilterHasProperty(f *pb.Filters, prop string) bool {
	if f == nil {
		return false
	}
	if f.GetTarget().GetProperty() == prop {
		return true
	}
	for _, child := range f.GetFilters() {
		if modalityOmitPerfFilterHasProperty(child, prop) {
			return true
		}
	}
	return false
}

func modalityOmitPerfRoute(corpusID string, modalityProjected bool) retrieval.Route {
	return retrieval.Route{
		CorpusID: corpusID,
		Generation: content.Generation{
			ID:                       "gen-" + corpusID,
			Collection:               InitialCollection,
			SpaceID:                  "space-text",
			SpacesProjected:          true,
			SourceNamespaceProjected: true,
			ItemKeywordsProjected:    true,
			ModalityProjected:        modalityProjected,
			Spaces: []content.GenerationSpace{{
				ID:            "space-text",
				Metric:        "cosine",
				Role:          content.SpaceServed,
				OwnerPluginID: "core.ingest",
			}},
		},
	}
}

func modalityOmitPerfGRPCStore(client denseSearchClient, vis visibility.Resolver, mod content.CorpusModalityResolver) *Store {
	store := New("http://index.invalid")
	store.Client.Transport = &schemaCountingTransport{
		schema: `{"properties":[{"name":"displayPayload"},{"name":"recordAcl"},{"name":"recordAclRestricted"},{"name":"modality"},{"name":"modalities"},{"name":"regionLabel"}]}`,
	}
	store.grpc = client
	store.Visibility = vis
	store.Modalities = mod
	store.vectors.Store(InitialCollection+"/"+store.VectorName(modalityOmitPerfRoute("corpus", true).Generation, "space-text"), true)
	return store
}

// Verifies single-modality omission restores pure unfiltered HNSW (req.Filters == nil)
// and omits modality bitmap filtering on BM25, while retaining explicit filters on
// mixed-modality, unknown-mask, disjoint-modality, evaluation, and ACL-restricted cases.
func TestModalityOmitPerfPureUnfilteredHNSWAndBM25(t *testing.T) {
	ctx := context.Background()
	scope := corpus.Scope{Organization: "org", Corpora: []string{"corpus"}}
	route := modalityOmitPerfRoute("corpus", true)
	publicVis := &modalityOmitPerfVisibility{
		sources: visibility.Sources{Revision: 1, Allowed: []string{"public"}},
		current: true,
	}
	restrictedVis := &modalityOmitPerfVisibility{
		sources: visibility.Sources{Revision: 1, Allowed: []string{"public"}, Denied: []string{"secret"}},
		current: true,
	}
	aclOverrideVis := &modalityOmitPerfVisibility{
		sources: visibility.Sources{Revision: 1, Allowed: []string{"public"}, RecordOverride: true},
		current: true,
	}

	cases := []struct {
		name               string
		enforced           bool
		vis                visibility.Resolver
		resolver           *modalityOmitPerfResolver
		req                retrieval.Request
		wantFiltersNil     bool
		wantModalityFilter bool
		wantACLFilter      bool
		wantFenceCalls     int32
	}{
		{
			name:               "unrestricted semantic text-only corpus omits modality for pure unfiltered HNSW",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     true,
			wantModalityFilter: false,
			wantFenceCalls:     1,
		},
		{
			name:               "enforced public semantic text-only corpus omits both visibility and modality for pure unfiltered HNSW",
			enforced:           true,
			vis:                publicVis,
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     true,
			wantModalityFilter: false,
			wantFenceCalls:     1,
		},
		{
			name:               "superset modalities [text,image] on text-only corpus omits modality filter",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text", "image"}, K: 10},
			wantFiltersNil:     true,
			wantModalityFilter: false,
			wantFenceCalls:     1,
		},
		{
			name:               "disjoint modalities [image] on text-only corpus MUST keep modality filter",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"image"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: true,
			wantFenceCalls:     0,
		},
		{
			name:               "mixed text+image corpus requesting [text] MUST keep modality filter",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText | content.ModalityMaskImage, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: true,
			wantFenceCalls:     0,
		},
		{
			name:               "unknown mask (Known=false) MUST keep modality filter",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: false}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: true,
			wantFenceCalls:     0,
		},
		{
			name:               "empty corpus mask (Mask=0, Known=true) MUST keep modality filter",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: 0, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: true,
			wantFenceCalls:     0,
		},
		{
			name:               "resolver error fails safe and keeps modality filter",
			resolver:           &modalityOmitPerfResolver{err: errors.New("db unavailable")},
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: true,
			wantFenceCalls:     0,
		},
		{
			name:               "nil resolver keeps modality filter",
			resolver:           nil,
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: true,
			wantFenceCalls:     0,
		},
		{
			name:               "evaluation plugin query always keeps modality filter",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", EvaluationPlugin: "eval.plugin", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: true,
			wantFenceCalls:     0,
		},
		{
			name:               "enforced restricted namespace preserves ACL filter while omitting redundant modality filter",
			enforced:           true,
			vis:                restrictedVis,
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: false,
			wantACLFilter:      true,
			wantFenceCalls:     1,
		},
		{
			name:               "enforced record ACL override preserves recordAcl filter while omitting redundant modality filter",
			enforced:           true,
			vis:                aclOverrideVis,
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: true}}),
			req:                retrieval.Request{Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: false,
			wantACLFilter:      true,
			wantFenceCalls:     1,
		},
		{
			name:               "BM25 lexical search on text-only corpus omits modalities bitmap filter",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText, Known: true}}),
			req:                retrieval.Request{Mode: "lexical", Query: "headline", Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false, // itemKind="item" filter still scopes item anchors
			wantModalityFilter: false,
			wantFenceCalls:     1,
		},
		{
			name:               "BM25 lexical search on mixed corpus keeps modalities bitmap filter",
			resolver:           modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{"corpus": {Mask: content.ModalityMaskText | content.ModalityMaskAudio, Known: true}}),
			req:                retrieval.Request{Mode: "lexical", Query: "headline", Modalities: []string{"text"}, K: 10},
			wantFiltersNil:     false,
			wantModalityFilter: true,
			wantFenceCalls:     0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured []*pb.SearchRequest
			var mu sync.Mutex
			client := denseSearchClient{
				search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
					mu.Lock()
					captured = append(captured, req)
					mu.Unlock()
					if req.GetGroupBy() != nil {
						return &pb.SearchReply{GroupByResults: []*pb.GroupByResult{
							denseSearchGroup("seg-1", denseSearchResult("seg-1", "v1", 0.1)),
						}}, nil
					}
					return &pb.SearchReply{Results: []*pb.SearchResult{denseSearchResult("seg-1", "v1", 0.1)}}, nil
				},
			}
			var mod content.CorpusModalityResolver
			if tc.resolver != nil {
				mod = tc.resolver
			}
			store := modalityOmitPerfGRPCStore(client, tc.vis, mod)
			runCtx := ctx
			if tc.enforced {
				runCtx = visibility.WithPrincipals(ctx, []string{"user:alice"})
			}
			if _, err := store.Search(runCtx, []retrieval.Route{route}, scope, tc.req); err != nil {
				t.Fatalf("Search failed: %v", err)
			}
			if len(captured) == 0 {
				t.Fatal("expected at least one Weaviate gRPC search request")
			}
			first := captured[0]
			if tc.wantFiltersNil && first.GetFilters() != nil {
				t.Fatalf("want Filters == nil for pure unfiltered HNSW, got: %v", first.GetFilters())
			}
			if !tc.wantFiltersNil && tc.wantModalityFilter && first.GetFilters() == nil {
				t.Fatalf("want non-nil Filters containing modality predicate, got nil")
			}
			hasMod := modalityOmitPerfFilterHasProperty(first.GetFilters(), modalityProperty) ||
				modalityOmitPerfFilterHasProperty(first.GetFilters(), modalitiesProperty)
			if hasMod != tc.wantModalityFilter {
				t.Fatalf("hasModalityFilter = %t, want %t (filters=%v)", hasMod, tc.wantModalityFilter, first.GetFilters())
			}
			if tc.wantACLFilter {
				hasACL := modalityOmitPerfFilterHasProperty(first.GetFilters(), sourceNamespaceProperty) ||
					modalityOmitPerfFilterHasProperty(first.GetFilters(), recordACLProperty) ||
					modalityOmitPerfFilterHasProperty(first.GetFilters(), recordACLRestrictedProperty)
				if !hasACL {
					t.Fatalf("expected ACL/visibility filter to be preserved, got: %v", first.GetFilters())
				}
			}
			if tc.enforced && tc.wantFiltersNil && tc.req.Mode == "semantic" {
				// Confirm item.go's pure unfiltered HNSW fast path triggered (limit widened to 48 + groupBy segmentId).
				if first.GetLimit() != 48 || first.GetGroupBy().GetPath()[0] != "segmentId" {
					t.Fatalf("expected item.go unfiltered HNSW fast path (limit=48, groupBy=segmentId), got limit=%d groupBy=%v",
						first.GetLimit(), first.GetGroupBy())
				}
			}
			if tc.resolver != nil && tc.resolver.currentCalls.Load() != tc.wantFenceCalls {
				t.Fatalf("CorpusModalitiesCurrent calls = %d, want %d", tc.resolver.currentCalls.Load(), tc.wantFenceCalls)
			}
		})
	}

	// Non-ModalityProjected generation must ALWAYS return ErrModalityFilterUnavailable
	// even when the resolver reports single-modality.
	t.Run("non-ModalityProjected generation still returns ErrModalityFilterUnavailable", func(t *testing.T) {
		res := modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{
			"corpus": {Mask: content.ModalityMaskText, Known: true},
		})
		store := modalityOmitPerfGRPCStore(denseSearchClient{
			search: func(*pb.SearchRequest) (*pb.SearchReply, error) {
				t.Fatal("Weaviate must not be queried for non-ModalityProjected generation")
				return nil, nil
			},
		}, nil, res)
		unprojected := modalityOmitPerfRoute("corpus", false)
		_, err := store.Search(ctx, []retrieval.Route{unprojected}, scope, retrieval.Request{
			Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10,
		})
		if !errors.Is(err, retrieval.ErrModalityFilterUnavailable) {
			t.Fatalf("err = %v, want ErrModalityFilterUnavailable", err)
		}
	})
}

// Verifies that in a multi-corpus search over native tenants, a text-only corpus
// runs pure unfiltered HNSW while a mixed-modality corpus retains its modality filter.
func TestModalityOmitPerfMultiCorpusPerRouteDecision(t *testing.T) {
	ctx := context.Background()
	rText := modalityOmitPerfRoute("text-only", true)
	rMixed := modalityOmitPerfRoute("mixed", true)
	scope := corpus.Scope{Organization: "org", Corpora: []string{"text-only", "mixed"}}
	res := modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{
		"text-only": {Mask: content.ModalityMaskText, Known: true},
		"mixed":     {Mask: content.ModalityMaskText | content.ModalityMaskImage, Known: true},
	})

	byTenant := map[string]*pb.Filters{}
	var mu sync.Mutex
	client := denseSearchClient{
		search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
			mu.Lock()
			byTenant[req.GetTenant()] = req.GetFilters()
			mu.Unlock()
			return &pb.SearchReply{Results: []*pb.SearchResult{denseSearchResult("seg-"+req.GetTenant(), "v1", 0.1)}}, nil
		},
	}
	store := modalityOmitPerfGRPCStore(client, nil, res)
	store.vectors.Store(InitialCollection+"/"+store.VectorName(rText.Generation, "space-text"), true)
	store.vectors.Store(InitialCollection+"/"+store.VectorName(rMixed.Generation, "space-text"), true)

	_, err := store.Search(ctx, []retrieval.Route{rText, rMixed}, scope, retrieval.Request{
		Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10,
	})
	if err != nil {
		t.Fatalf("multi-corpus Search failed: %v", err)
	}
	textTenant := tenantName("org", "text-only", rText.Generation.ID)
	mixedTenant := tenantName("org", "mixed", rMixed.Generation.ID)
	if f := byTenant[textTenant]; f != nil {
		t.Fatalf("text-only route should run unfiltered HNSW (Filters==nil), got: %v", f)
	}
	if f := byTenant[mixedTenant]; !modalityOmitPerfFilterHasProperty(f, modalityProperty) {
		t.Fatalf("mixed route must retain modality filter, got: %v", f)
	}
}

// Verifies that when a second modality (image) is ingested concurrently while an
// unfiltered search is in flight, the post-search fence discards unfiltered results
// and retries with the explicit modality filter enforced (both unrestricted and enforced).
func TestModalityOmitPerfConcurrentSecondModalityInvalidation(t *testing.T) {
	for _, enforced := range []bool{false, true} {
		for _, fenceError := range []bool{false, true} {
			name := "unrestricted"
			if enforced {
				name = "enforced"
			}
			if fenceError {
				name += "_fence_error"
			} else {
				name += "_second_modality_ingested"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				if enforced {
					ctx = visibility.WithPrincipals(ctx, []string{"user:alice"})
				}
				scope := corpus.Scope{Organization: "org", Corpora: []string{"corpus"}}
				route := modalityOmitPerfRoute("corpus", true)
				res := modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{
					"corpus": {Mask: content.ModalityMaskText, Known: true},
				})
				if fenceError {
					res.currentErr = errors.New("temporary postgres error")
				} else {
					res.liveStates = map[string]content.CorpusModalityState{
						"corpus": {Mask: content.ModalityMaskText | content.ModalityMaskImage, Known: true},
					}
				}
				vis := &modalityOmitPerfVisibility{
					sources: visibility.Sources{Revision: 1, Allowed: []string{"public"}},
					current: true,
				}
				var calls atomic.Int32
				var filters []*pb.Filters
				var mu sync.Mutex
				client := denseSearchClient{
					search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
						n := calls.Add(1)
						mu.Lock()
						filters = append(filters, req.GetFilters())
						mu.Unlock()
						seg := "stale-image-seg"
						if modalityOmitPerfFilterHasProperty(req.GetFilters(), modalityProperty) {
							seg = "filtered-text-seg"
						}
						if req.GetGroupBy() != nil && n == 1 {
							return &pb.SearchReply{GroupByResults: []*pb.GroupByResult{
								denseSearchGroup(seg, denseSearchResult(seg, "v1", 0.1)),
							}}, nil
						}
						return &pb.SearchReply{Results: []*pb.SearchResult{denseSearchResult(seg, "v1", 0.1)}}, nil
					},
				}
				store := modalityOmitPerfGRPCStore(client, vis, res)
				hits, err := store.Search(ctx, []retrieval.Route{route}, scope, retrieval.Request{
					Mode: "semantic", Space: "space-text", Vector: []float32{1, 0}, Modalities: []string{"text"}, K: 10,
				})
				if err != nil {
					t.Fatalf("Search failed: %v", err)
				}
				if got := calls.Load(); got != 2 {
					t.Fatalf("Weaviate calls = %d, want 2 (attempt 1 unfiltered, attempt 2 filtered retry)", got)
				}
				if filters[0] != nil {
					t.Fatalf("attempt 1 should omit modality filter, got: %v", filters[0])
				}
				if !modalityOmitPerfFilterHasProperty(filters[1], modalityProperty) {
					t.Fatalf("attempt 2 retry MUST enforce modality filter, got: %v", filters[1])
				}
				if len(hits) != 1 || hits[0].SegmentID != "filtered-text-seg" {
					t.Fatalf("hits = %+v, want only filtered-text-seg (unfiltered stale results must be discarded)", hits)
				}
			})
		}
	}
}

// Verifies end-to-end with fakeWeaviate that publishing a second modality via
// Publish or PublishDocuments immediately invalidates the observer cache so the
// next modalities:["text"] query retains the filter and excludes the image segment.
func TestModalityOmitPerfPublishInvalidatesCache(t *testing.T) {
	for _, batched := range []bool{false, true} {
		name := "Publish"
		if batched {
			name = "PublishDocuments"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			g := batchGeneration(false)
			g.ModalityProjected = true
			f := newFakeWeaviate()
			s := f.store()
			res := modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{
				"corpus": {Mask: content.ModalityMaskText, Known: true},
			})
			s.Modalities = res

			textDoc := batchDocuments(t, g, 1, 1, 4, 1)[0]
			textDoc.Segmentation.Segments[0].ID = "seg-text-only"
			if err := s.Publish(ctx, g, batchOrg, "corpus", textDoc.Namespace, textDoc.Version, textDoc.Segmentation); err != nil {
				t.Fatal(err)
			}

			// First search on text-only corpus omits modality filter and returns text segment.
			hits, err := s.Search(ctx, []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: batchOrg}, retrieval.Request{
				Query: "passage", Mode: "lexical", Modalities: []string{"text"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) != 1 || hits[0].SegmentID != "seg-text-only" {
				t.Fatalf("initial text-only hits = %+v, want [seg-text-only]", hits)
			}
			if res.currentCalls.Load() != 1 {
				t.Fatalf("expected 1 fence check on omitted text-only search, got %d", res.currentCalls.Load())
			}

			// Publish a second document carrying an image segment.
			imgDoc := batchDocuments(t, g, 1, 1, 4, 1)[0]
			imgDoc.Version.ID = "v-img"
			imgDoc.Version.RecordID = "r-img"
			imgDoc.Segmentation.ID = "s-img"
			imgDoc.Segmentation.VersionID = "v-img"
			imgDoc.Segmentation.Segments[0].ID = "seg-new-image"
			imgDoc.Segmentation.Segments[0].Derivation.Modality = content.ModalityImage
			imgDoc.Segmentation.Segments[0].Derivation.Region = &content.ImageRegion{CoordinateSystem: "normalized_bbox", Width: 1, Height: 1}
			for i := range imgDoc.Embeddings {
				imgDoc.Embeddings[i].Artifact.SegmentID = "seg-new-image"
				imgDoc.Embeddings[i].Artifact.VersionID = "v-img"
				imgDoc.Embeddings[i].Artifact.SegmentationID = "s-img"
			}
			if batched {
				if err := s.PublishDocuments(ctx, g, batchOrg, "corpus", []retrieval.DocumentProjection{imgDoc}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := s.Publish(ctx, g, batchOrg, "corpus", imgDoc.Namespace, imgDoc.Version, imgDoc.Segmentation); err != nil {
					t.Fatal(err)
				}
			}

			// Next modalities:["text"] search MUST retain the filter and NEVER return seg-new-image.
			fenceBefore := res.currentCalls.Load()
			hits, err = s.Search(ctx, []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: batchOrg}, retrieval.Request{
				Query: "passage", Mode: "lexical", Modalities: []string{"text"},
			})
			if err != nil {
				t.Fatal(err)
			}
			var gotIDs []string
			for _, h := range hits {
				gotIDs = append(gotIDs, h.SegmentID)
			}
			if !slices.Equal(gotIDs, []string{"seg-text-only"}) {
				t.Fatalf("post-image text search hits = %v, want [seg-text-only]", gotIDs)
			}
			if res.currentCalls.Load() != fenceBefore {
				t.Fatalf("mixed corpus should keep explicit modality filter without omission fence, got %d extra calls", res.currentCalls.Load()-fenceBefore)
			}

			// Meanwhile, requesting ["image"] returns only the image segment.
			imgHits, err := s.Search(ctx, []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: batchOrg}, retrieval.Request{
				Query: "passage", Mode: "lexical", Modalities: []string{"image"},
			})
			if err != nil {
				t.Fatal(err)
			}
			var imgIDs []string
			for _, h := range imgHits {
				if !slices.Contains(imgIDs, h.SegmentID) {
					imgIDs = append(imgIDs, h.SegmentID)
				}
			}
			if !slices.Equal(imgIDs, []string{"seg-new-image"}) {
				t.Fatalf("image search unique segments = %v, want [seg-new-image]", imgIDs)
			}

			// Verify GraphQL path omits modality where clause on text-only corpus.
			textOnlyRes := modalityOmitPerfNewResolver(map[string]content.CorpusModalityState{
				"corpus": {Mask: content.ModalityMaskText, Known: true},
			})
			s.Modalities = textOnlyRes
			omittedCtx := withOmittedModalities(ctx, map[string]uint8{"corpus": content.ModalityMaskText})
			where, err := s.itemWhere(omittedCtx, []retrieval.Route{modalityOmitPerfRoute("corpus", true)}, corpus.Scope{Organization: batchOrg}, retrieval.Request{Modalities: []string{"text"}}, "vector")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(where.String(), modalityProperty) {
				t.Fatalf("omitted itemWhere should not contain modality property, got: %s", where.String())
			}
		})
	}
}
