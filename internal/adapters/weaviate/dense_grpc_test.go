package weaviate

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type denseSearchClient struct {
	pb.WeaviateClient
	search func(*pb.SearchRequest) (*pb.SearchReply, error)
}

func (c denseSearchClient) Search(_ context.Context, request *pb.SearchRequest, _ ...grpc.CallOption) (*pb.SearchReply, error) {
	return c.search(request)
}

func runDenseGRPCSearch(ctx context.Context, resolver visibility.Resolver, request retrieval.Request, client denseSearchClient) ([]content.Candidate, error) {
	store := New("http://index.invalid")
	store.Client.Transport = &schemaCountingTransport{schema: `{"properties":[{"name":"displayPayload"}]}`}
	store.grpc = client
	store.Visibility = resolver
	routes := []retrieval.Route{{CorpusID: "corpus", Generation: content.Generation{
		ID: "generation", Collection: InitialCollection, ItemKeywordsProjected: true,
	}}}
	return store.Search(ctx, routes, corpus.Scope{Organization: "organization", Corpora: []string{"corpus"}}, request)
}

func denseSearchResult(segment, version string, distance float32) *pb.SearchResult {
	return &pb.SearchResult{
		Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: map[string]*pb.Value{
			"generationId":   {Kind: &pb.Value_TextValue{TextValue: "generation"}},
			"versionId":      {Kind: &pb.Value_TextValue{TextValue: version}},
			"segmentId":      {Kind: &pb.Value_TextValue{TextValue: segment}},
			"displayPayload": {Kind: &pb.Value_TextValue{TextValue: `{}`}},
		}}},
		Metadata: &pb.MetadataResult{Distance: distance, DistancePresent: true},
	}
}

func denseSearchGroup(name string, result *pb.SearchResult) *pb.GroupByResult {
	return &pb.GroupByResult{Name: name, Objects: []*pb.SearchResult{result}}
}

func denseHitSegments(hits []content.Candidate) []string {
	segments := make([]string, 0, len(hits))
	for _, hit := range hits {
		segments = append(segments, hit.SegmentID)
	}
	return segments
}

func TestSmallSemanticSearchGroupsVersionsInGRPC(t *testing.T) {
	for _, tc := range []struct {
		name            string
		k               int
		tieWithinGroup  bool
		tieAcrossCutoff bool
	}{
		{name: "K=10", k: 10},
		{name: "K=20", k: 20},
		{name: "tied passages within a version", k: 10, tieWithinGroup: true},
		{name: "tied versions at the reply cutoff", k: 10, tieAcrossCutoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := tc.k
			var groups []*pb.GroupByResult
			var raw []*pb.SearchResult
			var want []string
			for i := range k + 2 {
				segment := fmt.Sprintf("passage-%02d", i)
				version := fmt.Sprintf("version-%02d", i)
				// Consecutive pairs tie on distance. Reverse the reply to
				// exercise both score order and the Segment ID tie-break.
				distance := float32(i/2) / 20
				if i == k {
					// The tie at K stays within the grouped reply when
					// its last group has a worse score.
					distance = float32((k-1)/2) / 20
				}
				if tc.tieAcrossCutoff && i >= k-1 {
					distance = 0.4
				}
				hit := denseSearchResult(segment, version, distance)
				raw = append(raw, hit)
				groups = append(groups, denseSearchGroup(version, hit))
				if i < k {
					want = append(want, segment)
				}
			}
			if tc.tieWithinGroup {
				loser := denseSearchResult("z-tied-passage", "version-00", 0)
				groups[0].Objects = []*pb.SearchResult{loser, raw[0]}
				raw = append([]*pb.SearchResult{loser}, raw...)
			} else if tc.tieAcrossCutoff {
				// This version was outside Weaviate's group cap and wins
				// the final place by Segment ID after the old 2K prefix.
				for i := range k {
					raw = append(raw, denseSearchResult(fmt.Sprintf("tail-passage-%02d", i), fmt.Sprintf("tail-version-%02d", i), 0.4))
				}
				raw = append(raw, denseSearchResult("ahead-of-passage-09", "another-version", 0.4))
				want[k-1] = "ahead-of-passage-09"
			} else {
				groups[0].Objects = append(groups[0].Objects, denseSearchResult("lower-ranked-passage", "version-00", 0.5))
			}
			slices.Reverse(groups)
			calls := 0
			wantCalls := 1
			fallback := tc.tieWithinGroup || tc.tieAcrossCutoff
			if fallback {
				wantCalls = 2
			}
			client := denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				calls++
				if calls == 2 && fallback && req.GetGroupBy() == nil && req.GetLimit() == 64 {
					return &pb.SearchReply{Results: raw}, nil
				}
				group := req.GetGroupBy()
				if calls != 1 || req.GetNearVector() == nil || req.GetLimit() != 64 ||
					!slices.Equal(group.GetPath(), []string{"versionId"}) ||
					group.GetObjectsPerGroup() != 2 || group.GetNumberOfGroups() != int32(k+2) {
					t.Errorf("unexpected version search request %d: %v", calls, req)
					return nil, status.Error(codes.InvalidArgument, "unexpected version search request")
				}
				return &pb.SearchReply{GroupByResults: groups}, nil
			}}
			hits, err := runDenseGRPCSearch(t.Context(), nil, retrieval.Request{
				Mode: "semantic", Vector: []float32{1}, GroupBy: "record", K: k,
			}, client)
			if got := denseHitSegments(hits); err != nil || calls != wantCalls || !slices.Equal(got, want) {
				t.Fatalf("search hits = %v, calls = %d, err = %v; want %v in %d calls", got, calls, err, want, wantCalls)
			}
		})
	}
}

type denseACLRevision struct {
	testSourcePartitions
	revision int64
}

func (p *denseACLRevision) Sources(context.Context, string, string, []string) (visibility.Sources, error) {
	return visibility.Sources{Allowed: []string{"public"}, RecordOverride: p.revision != 0, Revision: p.revision}, nil
}

func (p *denseACLRevision) Current(_ context.Context, _ string, revisions map[string]int64) (bool, error) {
	revision, ok := revisions["corpus"]
	return ok && revision == p.revision, nil
}

func matchesDenseACL(t *testing.T, f *pb.Filters, acl []string) bool {
	t.Helper()
	if f == nil {
		return true
	}
	switch f.GetOperator() {
	case pb.Filters_OPERATOR_AND:
		return !slices.ContainsFunc(f.GetFilters(), func(child *pb.Filters) bool {
			return !matchesDenseACL(t, child, acl)
		})
	case pb.Filters_OPERATOR_OR:
		return slices.ContainsFunc(f.GetFilters(), func(child *pb.Filters) bool {
			return matchesDenseACL(t, child, acl)
		})
	case pb.Filters_OPERATOR_NOT_EQUAL:
		if f.GetTarget().GetProperty() == "recordAclRestricted" {
			return (len(acl) != 0) != f.GetValueBoolean()
		}
	case pb.Filters_OPERATOR_CONTAINS_ANY:
		if f.GetTarget().GetProperty() == "recordAcl" {
			return slices.ContainsFunc(acl, func(principal string) bool {
				return slices.Contains(f.GetValueTextArray().GetValues(), principal)
			})
		}
	}
	t.Errorf("unsupported ACL filter: %v", f)
	return false
}

func TestFencedDenseSearchGroupsSegmentsAndChecksACLRevision(t *testing.T) {
	for _, tc := range []struct {
		name         string
		admitACL     bool
		rejectGroups bool
		tiedCutoff   bool
		wantCalls    int
		want         []string
	}{
		{name: "unfiltered", wantCalls: 1, want: []string{"first", "second"}},
		{name: "first ACL admitted during search", admitACL: true, wantCalls: 2, want: []string{"second"}},
		{name: "grouping unavailable", rejectGroups: true, wantCalls: 2, want: []string{"first", "second"}},
		{name: "tied segments at the reply cutoff", tiedCutoff: true, wantCalls: 2, want: []string{
			"first", "ahead-of-passage", "passage-00", "passage-01", "passage-02", "passage-03",
			"passage-04", "passage-05", "passage-06", "passage-07",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := &denseACLRevision{}
			firstVersion := "public-version"
			if tc.admitACL {
				firstVersion = "restricted-version"
			}
			first := denseSearchResult("first", firstVersion, 0.1)
			second := denseSearchResult("second", "public-version", 0.2)
			groups := []*pb.GroupByResult{denseSearchGroup("first", first), denseSearchGroup("second", second)}
			raw := []*pb.SearchResult{first, second}
			if tc.tiedCutoff {
				groups = groups[:1]
				raw = raw[:1]
				for i := range 11 {
					segment := fmt.Sprintf("passage-%02d", i)
					hit := denseSearchResult(segment, "public-version", 0.2)
					groups = append(groups, denseSearchGroup(segment, hit))
					raw = append(raw, hit)
				}
				raw = append(raw, denseSearchResult("ahead-of-passage", "public-version", 0.2))
			}
			calls := 0
			client := denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				calls++
				if req.GetNearVector() == nil || req.GetTenant() == "" {
					t.Errorf("want a tenant-scoped vector search, got %v", req)
					return nil, status.Error(codes.InvalidArgument, "expected tenant-scoped vector search")
				}
				switch calls {
				case 1:
					group := req.GetGroupBy()
					if req.GetFilters() != nil || req.GetLimit() != 48 ||
						!slices.Equal(group.GetPath(), []string{"segmentId"}) ||
						group.GetObjectsPerGroup() != 1 || group.GetNumberOfGroups() != 12 {
						t.Errorf("want an unfiltered 48-passage scan returning 12 segment groups, got %v", req)
						return nil, status.Error(codes.InvalidArgument, "expected segment groups")
					}
					if tc.rejectGroups {
						return nil, status.Error(codes.Unimplemented, "grouping unsupported")
					}
					if tc.admitACL {
						// Commit the first ACL before returning the in-flight
						// reply. The unfiltered query still sees both passages.
						policy.revision++
					}
					return &pb.SearchReply{GroupByResults: groups}, nil
				case 2:
					if (tc.rejectGroups || tc.tiedCutoff) && req.GetFilters() == nil && req.GetGroupBy() == nil && req.GetLimit() == 48 &&
						slices.Contains(req.GetProperties().GetNonRefProperties(), "displayPayload") {
						return &pb.SearchReply{Results: raw}, nil
					}
					if tc.admitACL && req.GetGroupBy() == nil && req.GetLimit() == 10 {
						reply := &pb.SearchReply{}
						if matchesDenseACL(t, req.GetFilters(), []string{"group:restricted"}) {
							reply.Results = append(reply.Results, first)
						}
						if matchesDenseACL(t, req.GetFilters(), nil) {
							reply.Results = append(reply.Results, second)
						}
						return reply, nil
					}
				}
				t.Errorf("unexpected dense request %d: %v", calls, req)
				return nil, status.Error(codes.InvalidArgument, "unexpected dense request")
			}}
			ctx := visibility.WithPrincipals(t.Context(), []string{"group:reader"})
			hits, err := runDenseGRPCSearch(ctx, policy, retrieval.Request{
				Mode: "semantic", Vector: []float32{1}, K: 10,
			}, client)
			if got := denseHitSegments(hits); err != nil || calls != tc.wantCalls || !slices.Equal(got, tc.want) {
				t.Fatalf("search hits = %v, calls = %d, err = %v; want %v in %d calls", got, calls, err, tc.want, tc.wantCalls)
			}
		})
	}
}

type multiRouteACLRevision struct {
	testSourcePartitions
	admitted atomic.Bool
}

func (p *multiRouteACLRevision) Sources(_ context.Context, _, corpusID string, _ []string) (visibility.Sources, error) {
	var revision int64 = 1
	if corpusID == "first" && p.admitted.Load() {
		revision = 2
	}
	return visibility.Sources{Allowed: []string{"public"}, RecordOverride: corpusID == "second" || revision == 2, Revision: revision}, nil
}

func (p *multiRouteACLRevision) Current(_ context.Context, _ string, revisions map[string]int64) (bool, error) {
	return revisions["first"] == 2 && revisions["second"] == 1, nil
}

func TestHybridNativeGroupingChecksPassageTiesAt64(t *testing.T) {
	winner := denseSearchResult("a-passage", "version", 0.1)
	other := denseSearchResult("z-passage", "version", 0.1)
	denseCalls := 0
	client := denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
		if req.GetBm25Search() != nil {
			return &pb.SearchReply{}, nil
		}
		denseCalls++
		group := req.GetGroupBy()
		if req.GetNearVector() != nil && req.GetLimit() == 64 {
			if denseCalls == 1 && slices.Equal(group.GetPath(), []string{"versionId"}) &&
				group.GetNumberOfGroups() == 64 && group.GetObjectsPerGroup() == 2 {
				return &pb.SearchReply{GroupByResults: []*pb.GroupByResult{{
					Name: "version", Objects: []*pb.SearchResult{other, winner},
				}}}, nil
			}
			if denseCalls == 2 && group == nil {
				return &pb.SearchReply{Results: []*pb.SearchResult{other, winner}}, nil
			}
		}
		t.Errorf("unexpected dense request %d: %v", denseCalls, req)
		return nil, status.Error(codes.InvalidArgument, "expected grouped tie check and raw fallback at 64 passages")
	}}
	hits, err := runDenseGRPCSearch(t.Context(), nil, retrieval.Request{
		Mode: "hybrid", Query: "harbour", Vector: []float32{1}, K: 32, GroupBy: "record",
	}, client)
	if got := denseHitSegments(hits); err != nil || denseCalls != 2 || !slices.Equal(got, []string{"a-passage"}) {
		t.Fatalf("hybrid hits = %v, dense calls = %d, err = %v; want [a-passage] after the raw fallback", got, denseCalls, err)
	}
}

func TestHybridNativeGroupingChecksVersionTiesAgainstThePassageWindow(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tenant       bool
		boundaryTie  bool
		shortWindow  bool
		limit        int
		wantFallback bool
	}{
		{name: "interior tie in a serving tenant", tenant: true},
		{name: "boundary tie in a serving tenant", tenant: true, boundaryTie: true, wantFallback: true},
		// Both tied groups score above the worst retained leader, so every
		// raw read holds them and Go orders them.
		{name: "interior tie across possible shards"},
		{name: "interior tie after a short initial window", tenant: true, shortWindow: true},
		{name: "worst-score tie across possible shards", boundaryTie: true, wantFallback: true},
		{name: "tie across the top-limit cutoff across possible shards", limit: 1, wantFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.tenant {
				ctx = context.WithValue(ctx, tenantKey{}, "tenant")
			}
			high := denseSearchResult("a", "high", 0.1)
			tied := denseSearchResult("b", "tied", 0.1)
			distance := float32(0.2)
			if tc.boundaryTie {
				distance = 0.1
			}
			low := denseSearchResult("c", "low", distance)
			initialDepth, maxDepth := 64, 64
			if tc.shortWindow {
				initialDepth, maxDepth = 40, 80
			}
			store := New("http://index.invalid")
			store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				if req.GetGroupBy().GetObjectsPerGroup() != 2 {
					return nil, status.Error(codes.InvalidArgument, "expected two passages per group")
				}
				if tc.shortWindow && req.GetLimit() == 40 {
					return &pb.SearchReply{GroupByResults: []*pb.GroupByResult{denseSearchGroup("high", high)}}, nil
				}
				if req.GetLimit() != uint32(maxDepth) {
					return nil, status.Error(codes.InvalidArgument, "unexpected passage depth")
				}
				return &pb.SearchReply{GroupByResults: []*pb.GroupByResult{
					denseSearchGroup("tied", tied), denseSearchGroup("high", high), denseSearchGroup("low", low),
				}}, nil
			}}
			branch := searchBranch{mode: "semantic", vector: []float32{1}}
			limit := 2
			if tc.limit > 0 {
				limit = tc.limit
			}
			dense, err := store.itemDenseGrouped(ctx, "Passages", branch, filter{}, limit, initialDepth, maxDepth, false, true, true, map[displayRowID]itemRow{})
			if tc.wantFallback {
				if err != errGroupByUnavailable {
					t.Fatalf("grouped search error = %v, want raw fallback", err)
				}
				return
			}
			if got := denseHitSegments(ordered(dense)); err != nil || !slices.Equal(got, []string{"a", "b", "c"}) {
				t.Fatalf("hits = %v, err = %v; want [a b c]", got, err)
			}
		})
	}
}

func TestHybridNativeGroupingRetriesOnlyWithCurrentRouteVisibility(t *testing.T) {
	for _, fusion := range []string{retrieval.FusionRelativeScore, retrieval.FusionRanked} {
		t.Run(fusion, func(t *testing.T) {
			const org = "organization"
			const generation = "generation"
			policy := &multiRouteACLRevision{}
			publicTenant := tenantName(org, "first", generation)
			controlTenant := tenantName(org, "second", generation)
			var publicCalls, controlCalls atomic.Int32
			groupsFor := func(tenant string, restricted bool) []*pb.GroupByResult {
				groups := make([]*pb.GroupByResult, 0, 21)
				if restricted {
					groups = append(groups, denseSearchGroup("new-acl", denseSearchResult("restricted", "new-acl", 0.01)))
				}
				for i := range 20 {
					id := fmt.Sprintf("%s-%02d", tenant, i)
					groups = append(groups, denseSearchGroup(id, denseSearchResult(id, id, 0.2+float32(i)/100)))
				}
				return groups
			}
			client := denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				if req.GetBm25Search() != nil {
					return &pb.SearchReply{}, nil
				}
				group := req.GetGroupBy()
				if req.GetNearVector() == nil || req.GetLimit() != 40 || group.GetNumberOfGroups() != 40 ||
					group.GetObjectsPerGroup() != 2 || !slices.Equal(group.GetPath(), []string{"versionId"}) {
					t.Errorf("unexpected hybrid dense request: %v", req)
					return nil, status.Error(codes.InvalidArgument, "expected native version grouping")
				}
				switch req.GetTenant() {
				case publicTenant:
					switch publicCalls.Add(1) {
					case 1:
						if req.GetFilters() != nil {
							t.Error("first route should start without the ACL filter")
						}
						policy.admitted.Store(true)
						return &pb.SearchReply{GroupByResults: groupsFor("first", true)}, nil
					case 2:
						if req.GetFilters() == nil || matchesDenseACL(t, req.GetFilters(), []string{"user:other"}) {
							t.Error("retry must exclude the admitted ACL")
						}
						return &pb.SearchReply{GroupByResults: groupsFor("first", false)}, nil
					}
				case controlTenant:
					controlCalls.Add(1)
					if req.GetFilters() == nil || matchesDenseACL(t, req.GetFilters(), []string{"user:other"}) {
						t.Error("ACL control must remain filtered on every attempt")
					}
					return &pb.SearchReply{GroupByResults: groupsFor("second", false)}, nil
				}
				return nil, status.Error(codes.InvalidArgument, "unexpected tenant or attempt")
			}}
			store := New("http://index.invalid")
			store.Client.Transport = &schemaCountingTransport{schema: `{"properties":[{"name":"displayPayload"}]}`}
			store.grpc, store.Visibility = client, policy
			gen := content.Generation{ID: generation, Collection: InitialCollection, ItemKeywordsProjected: true}
			routes := []retrieval.Route{{CorpusID: "first", Generation: gen}, {CorpusID: "second", Generation: gen}}
			ctx := visibility.WithPrincipals(t.Context(), []string{"user:reader"})
			request := retrieval.Request{Mode: "hybrid", Query: "public documents", Vector: []float32{1}, K: 20, GroupBy: "record",
				Hybrid: &retrieval.HybridOptions{Alpha: 0.5, Fusion: fusion}}
			hits, err := store.Search(ctx, routes, corpus.Scope{Organization: org, Corpora: []string{"*"}}, request)
			got := denseHitSegments(hits)
			if err != nil || publicCalls.Load() != 2 || controlCalls.Load() != 2 || len(got) != 20 ||
				!slices.Contains(got, "first-00") || !slices.Contains(got, "second-00") || slices.Contains(got, "restricted") {
				t.Fatalf("hits=%v, public calls=%d, control calls=%d, err=%v", got, publicCalls.Load(), controlCalls.Load(), err)
			}
		})
	}
}

// A collection with the required item schema but no optional display
// properties can return passages and image identities in the ranked reply.
func TestRankedPassagesWithoutDisplaySchema(t *testing.T) {
	ctx := t.Context()
	store := New("http://index.invalid")
	store.Client.Transport = &schemaCountingTransport{schema: `{"properties":[{"name":"versionId"},{"name":"passageText"}]}`}
	const text = "The ferry departs before dawn."
	textRow := denseSearchResult("text-segment", "text-version", 0.25)
	imageRow := denseSearchResult("image-segment", "image-version", 0.5)
	for _, r := range []*pb.SearchResult{textRow, imageRow} {
		delete(r.Properties.NonRefProps.Fields, displayPayload)
	}
	textRow.Properties.NonRefProps.Fields[passageText] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: text}}
	var searches atomic.Int64
	store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
		searches.Add(1)
		fields := req.GetProperties().GetNonRefProperties()
		if !slices.Contains(fields, "versionId") || !slices.Contains(fields, passageText) ||
			slices.Contains(fields, compactDisplayProperty) || slices.Contains(fields, displayPayload) {
			return nil, fmt.Errorf("unexpected ranked projection fields: %v", fields)
		}
		return &pb.SearchReply{Results: []*pb.SearchResult{imageRow, textRow}}, nil
	}}
	routes := []retrieval.Route{{CorpusID: "corpus", Generation: content.Generation{
		ID: "generation", Collection: InitialCollection, ItemKeywordsProjected: true,
	}}}
	scope := corpus.Scope{Organization: "organization", Corpora: []string{"corpus"}}
	hits, err := store.Search(ctx, routes, scope, retrieval.Request{
		Mode: "semantic", Query: "ferry", K: 2,
		Vector: []float32{1, 0},
	})
	if err != nil || !slices.Equal(denseHitSegments(hits), []string{"text-segment", "image-segment"}) || searches.Load() != 1 {
		t.Fatalf("ranked hits=%+v searches=%d error=%v, want text and image in score order from one RPC", hits, searches.Load(), err)
	}
	for i, want := range []struct{ version, text string }{{"text-version", text}, {"image-version", ""}} {
		h := hits[i]
		if d := h.DisplayPayload; d == nil || !d.Compact || d.VersionID != want.version || h.Text != want.text {
			t.Fatalf("hit %s should carry its ranked text and Version ID: %+v / %+v", h.SegmentID, h, d)
		}
	}
}

// A reader that cached the legacy field can transition to a compact writer
// even when the ranked passage is already usable without it.
func TestRankedPassageDiscoversCompactDisplayAfterLegacyCache(t *testing.T) {
	store := New("http://index.invalid")
	const collection = "Passages"
	transport := &schemaCountingTransport{schema: `{"properties":[{"name":"displayPayload"},{"name":"compactDisplayPayload"}]}`}
	store.Client.Transport = transport
	store.noteDisplaySchema(collection, true, false)
	ranked := itemRow{SegmentID: "hit", VersionID: "version", GenerationID: "generation", Text: "the later passage"}
	candidate := ranked.candidate(false)
	candidates := []content.Candidate{candidate}
	var calls int
	store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
		calls++
		fields := req.GetProperties().GetNonRefProperties()
		if !slices.Contains(fields, compactDisplayProperty) {
			return nil, fmt.Errorf("display read missed the newly discovered property: %v", fields)
		}
		r := denseSearchResult(ranked.SegmentID, ranked.VersionID, 0.25)
		r.Properties.NonRefProps.Fields[passageText] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: ranked.Text}}
		r.Properties.NonRefProps.Fields[compactDisplayProperty] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: `{"cm":{"language":"en"}}`}}
		return &pb.SearchReply{Results: []*pb.SearchResult{r}}, nil
	}}
	store.loadCandidateDisplay(t.Context(), collection, "organization", candidates, map[displayRowID]itemRow{displayRowKey(ranked): ranked}, false)
	got := candidates[0]
	if d := got.DisplayPayload; d == nil || !d.Compact || got.Text != ranked.Text ||
		string(d.CommonMetadata) != `{"language":"en"}` || transport.gets.Load() != 1 || calls != 1 {
		t.Fatalf("compact display after rollout = %+v for %s, schema reads=%d display reads=%d", d, got.SegmentID, transport.gets.Load(), calls)
	}
}
