package weaviate

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
)

type rankedPassageCall struct {
	tenant string
	fields []string
}

// A small ranked window inlines passage text and display only when the read
// stays on one shard. A multi-shard fan-out ranks on identities alone so the
// merge discard does not pay for every sub-tenant's full window.
func TestRankedPassagesInlineDisplayHonorsShardFanout(t *testing.T) {
	const collection = InitialCollection
	for _, tc := range []struct {
		name       string
		shards     int
		pinned     string
		wantCalls  int
		wantInline bool
	}{
		{name: "unsharded", wantCalls: 1, wantInline: true},
		{name: "fanout pinned to one shard", shards: 8, pinned: "one-version", wantCalls: 1, wantInline: true},
		{name: "multi-shard fanout", shards: 4, wantCalls: 4, wantInline: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.shards > 0 {
				var err error
				ctx, err = withShardFanout(ctx, subtenantWireGeneration(tc.shards, true), subtenantWireOrg, subtenantWireCorpus)
				if err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			var calls []rankedPassageCall
			store := New("http://index.invalid")
			store.noteDisplaySchema(collection, false, true)
			store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				mu.Lock()
				calls = append(calls, rankedPassageCall{tenant: req.GetTenant(), fields: slices.Clone(req.GetProperties().GetNonRefProperties())})
				mu.Unlock()
				row := denseSearchResult("segment-"+req.GetTenant(), "version", 0.25)
				row.Properties.NonRefProps.Fields[passageText] = textValue("passage")
				row.Properties.NonRefProps.Fields[compactDisplayProperty] = textValue(`{"l":"lead"}`)
				return &pb.SearchReply{Results: []*pb.SearchResult{row}}, nil
			}}
			where := filter{}
			if tc.pinned != "" {
				where = and(equal(itemKind, segmentKind), equal("versionId", tc.pinned))
			}
			branch := searchBranch{mode: "semantic", vector: []float32{1}}
			rows, err := store.searchRankedPassages(ctx, collection, branch, where, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != tc.wantCalls || len(rows) != tc.wantCalls {
				t.Fatalf("got %d calls and %d rows, want %d of each", len(calls), len(rows), tc.wantCalls)
			}
			for _, call := range calls {
				text := slices.Contains(call.fields, passageText)
				display := slices.Contains(call.fields, compactDisplayProperty)
				if text != tc.wantInline || display != tc.wantInline {
					t.Fatalf("ranking requested text=%t display=%t, want both %t: %v", text, display, tc.wantInline, call.fields)
				}
				if !slices.Contains(call.fields, "versionId") {
					t.Fatalf("ranking dropped versionId: %v", call.fields)
				}
			}
			if tc.wantInline && rows[0].Text != "passage" {
				t.Fatalf("single-shard inline row lost its passage text: %+v", rows[0])
			}
		})
	}
}

func twoShardVersions(t *testing.T, shardCount int) []string {
	t.Helper()
	byShard := map[int]string{}
	for i := 0; len(byShard) < 2; i++ {
		version := fmt.Sprintf("version-%d", i)
		byShard[versionShard(version, shardCount)] = version
		if i > 10*shardCount {
			t.Fatalf("could not find Versions in two of %d shards", shardCount)
		}
	}
	versions := make([]string, 0, len(byShard))
	for _, version := range byShard {
		versions = append(versions, version)
	}
	return versions
}

// A small sparse window reads passage text and display inline only when the
// pinned Versions live on one shard. Across shards it declines the inline
// path so the lean scan runs and only the final winners read display.
func TestSmallSparsePassageWindowInlineDisplayHonorsShardFanout(t *testing.T) {
	const collection = InitialCollection
	for _, tc := range []struct {
		name       string
		versions   []string
		wantCalls  int
		wantInline bool
	}{
		{name: "multi-shard window", versions: twoShardVersions(t, 8), wantCalls: 0, wantInline: false},
		{name: "single-shard window", versions: []string{"one-version"}, wantCalls: 1, wantInline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, err := withShardFanout(t.Context(), subtenantWireGeneration(8, true), subtenantWireOrg, subtenantWireCorpus)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var calls []rankedPassageCall
			store := New("http://index.invalid")
			store.noteDisplaySchema(collection, false, true)
			store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				mu.Lock()
				calls = append(calls, rankedPassageCall{tenant: req.GetTenant(), fields: slices.Clone(req.GetProperties().GetNonRefProperties())})
				mu.Unlock()
				row := denseSearchResult("segment-"+req.GetTenant(), "version", 0.25)
				row.Properties.NonRefProps.Fields[passageText] = textValue("passage")
				row.Properties.NonRefProps.Fields[compactDisplayProperty] = textValue(`{"l":"lead"}`)
				return &pb.SearchReply{Results: []*pb.SearchResult{row}}, nil
			}}
			pin := containsAny("versionId", tc.versions)
			rows, inline := store.smallSparsePassageWindow(ctx, collection, exactPassageFilter(equal(itemKind, segmentKind)), pin, len(tc.versions), 5)
			if len(calls) != tc.wantCalls || inline != tc.wantInline {
				t.Fatalf("got %d calls and inline=%t, want %d and %t", len(calls), inline, tc.wantCalls, tc.wantInline)
			}
			if tc.wantInline {
				fields := calls[0].fields
				if !slices.Contains(fields, passageText) || !slices.Contains(fields, compactDisplayProperty) ||
					len(rows) != 1 || rows[0].Text != "passage" {
					t.Fatalf("single-shard window lost its inline text and display: %v %+v", fields, rows)
				}
			}
		})
	}
}

type displayFanoutCall struct {
	tenant  string
	fields  []string
	filters *pb.Filters
}

type displayFanoutRecorder struct {
	*fakeWeaviate
	mu    sync.Mutex
	calls []displayFanoutCall
}

func (r *displayFanoutRecorder) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	r.mu.Lock()
	r.calls = append(r.calls, displayFanoutCall{
		tenant:  req.GetTenant(),
		fields:  slices.Clone(req.GetProperties().GetNonRefProperties()),
		filters: req.GetFilters(),
	})
	r.mu.Unlock()
	return r.fakeWeaviate.Search(ctx, req, opts...)
}

func protoContainsAnyValues(f *pb.Filters, property string) []string {
	if f == nil {
		return nil
	}
	if f.GetOperator() == pb.Filters_OPERATOR_CONTAINS_ANY && f.GetTarget().GetProperty() == property {
		return f.GetValueTextArray().GetValues()
	}
	for _, child := range f.GetFilters() {
		if values := protoContainsAnyValues(child, property); values != nil {
			return values
		}
	}
	return nil
}

// Ranking a sharded item search transfers identities only. Every display
// read is pinned to winning Versions and reaches only the sub-tenants that
// own them, then attaches the winning passage text and display copy.
func TestShardedItemSearchFetchesDisplayOnlyForWinners(t *testing.T) {
	const shards = 8
	ctx := t.Context()
	g := subtenantWireGeneration(shards, true)
	docs := subtenantWireDocuments(t, g, 9)
	f := newFakeWeaviate()
	s := subtenantWireStore(f)
	if err := s.PublishDocuments(ctx, g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
		t.Fatal(err)
	}
	recorder := &displayFanoutRecorder{fakeWeaviate: f}
	s.grpc = recorder
	hits, err := s.Search(ctx, []retrieval.Route{subtenantWireRoute(g)}, subtenantWireScope(), retrieval.Request{
		Query: "beacon", Mode: "semantic", K: 5, GroupBy: "record", Vector: []float32{1, 0, 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 5 {
		t.Fatalf("search returned %d hits, want 5", len(hits))
	}
	winners := make(map[string]bool, len(hits))
	owningShards := make(map[string]bool, len(hits))
	for _, hit := range hits {
		winners[hit.VersionID] = true
		owningShards[subtenantWireTenantOf(shards, hit.VersionID)] = true
		if hit.DisplayPayload == nil {
			t.Fatalf("winning passage %s has no display payload: %+v", hit.SegmentID, hit)
		}
	}

	recorder.mu.Lock()
	calls := slices.Clone(recorder.calls)
	recorder.mu.Unlock()
	var ranking, display int
	for _, call := range calls {
		text := slices.Contains(call.fields, passageText)
		displayCopy := slices.Contains(call.fields, compactDisplayProperty) || slices.Contains(call.fields, displayPayload)
		if !protoHasFilterProperty(call.filters, "segmentId") {
			ranking++
			if text || displayCopy {
				t.Fatalf("ranking fan-out requested passage text or display: %v", call.fields)
			}
			continue
		}
		display++
		if !text || !displayCopy {
			t.Fatalf("display read dropped passage text or display copy: %v", call.fields)
		}
		versions := protoContainsAnyValues(call.filters, "versionId")
		if !owningShards[call.tenant] {
			t.Fatalf("display read reached non-winning sub-tenant %q", call.tenant)
		}
		if len(versions) == 0 {
			t.Fatalf("display read did not pin winning Versions: %v", call.filters)
		}
		for _, version := range versions {
			if !winners[version] {
				t.Fatalf("display read asked for non-winning Version %q", version)
			}
		}
	}
	if ranking == 0 || display == 0 {
		t.Fatalf("ranked with %d ranking and %d display reads, want both", ranking, display)
	}
}
