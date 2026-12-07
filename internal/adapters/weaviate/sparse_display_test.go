package weaviate

import (
	"slices"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSmallSparseWindowScoresCompleteCopiesAndRescansDuplicates(t *testing.T) {
	const collection = "Passages"
	const text = "Ferry repairs are complete and harbour inspection teams published the full inspection schedule for winter."
	for _, tc := range []struct {
		name      string
		compact   bool
		emptyText bool
		duplicate bool
		oversize  bool
		wantCalls int
	}{
		{name: "complete", compact: true, wantCalls: 1},
		{name: "duplicate snapshot", compact: true, duplicate: true, wantCalls: 3},
		{name: "photo without compact display", wantCalls: 1},
		{name: "empty photo passages without compact display", emptyText: true, wantCalls: 1},
		{name: "duplicate photo without compact display", duplicate: true, wantCalls: 3},
		{name: "oversize photo window", oversize: true, wantCalls: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := New("http://index.invalid")
			store.noteDisplaySchema(collection, false, tc.compact)
			segment := func(id, passage string) *pb.SearchResult {
				return &pb.SearchResult{Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{
					Fields: map[string]*pb.Value{
						"segmentId":    {Kind: &pb.Value_TextValue{TextValue: id}},
						"versionId":    {Kind: &pb.Value_TextValue{TextValue: "version"}},
						"generationId": {Kind: &pb.Value_TextValue{TextValue: "generation"}},
						passageText:    {Kind: &pb.Value_TextValue{TextValue: passage}},
					},
				}}}
			}
			first := segment("a-footer", "Page 1 of 8")
			best := segment("z-inspection", text)
			wantSegment, wantText := "z-inspection", text
			if tc.emptyText {
				first, best = segment("a-footer", ""), segment("z-inspection", "")
				wantSegment, wantText = "a-footer", ""
			}
			if tc.compact {
				best.Properties.NonRefProps.Fields[compactDisplayProperty] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: `{"cm":{"language":"en"}}`}}
			}
			calls := 0
			store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				calls++
				sortBy := req.GetSortBy()
				fields := req.GetProperties().GetNonRefProperties()
				if (calls != 1 || !tc.compact) && (len(sortBy) != 1 || !slices.Equal(sortBy[0].GetPath(), []string{"segmentId"})) {
					t.Fatalf("expected segment-ID order: %v", req)
				}
				if calls == 1 {
					if (tc.compact && len(sortBy) != 0) || slices.Contains(fields, compactDisplayProperty) != tc.compact ||
						!slices.Contains(fields, passageText) {
						t.Fatalf("expected text in the first window: %v", req)
					}
					if tc.oversize {
						return nil, status.Error(codes.ResourceExhausted, "received message larger than max")
					}
					rows := []*pb.SearchResult{best, first}
					if !tc.compact {
						rows = []*pb.SearchResult{first, best}
					}
					if tc.duplicate {
						rows = append(rows, best)
					}
					return &pb.SearchReply{Results: rows}, nil
				}
				if calls == 2 {
					if slices.Contains(fields, passageText) {
						t.Fatalf("expected metadata-only fallback: %v", req)
					}
					return &pb.SearchReply{Results: []*pb.SearchResult{segment("a-footer", ""), segment("z-inspection", "")}}, nil
				}
				if !slices.Contains(fields, passageText) ||
					!protoHasContainsAny(req.GetFilters(), "segmentId", []string{"a-footer", "z-inspection"}) {
					t.Fatalf("expected a text read pinned to both segment IDs: %v", req)
				}
				return &pb.SearchReply{Results: []*pb.SearchResult{first, best}}, nil
			}}
			top := []content.Candidate{{GenerationID: "generation", VersionID: "version"}}
			q := retrieval.Request{}
			if !tc.compact {
				q.Modalities = []string{"image"}
			}
			rows, exhausted, err := store.selectSparseGroupedPassages(t.Context(), collection, equal(itemKind, segmentKind),
				top, itemPassageTerms("harbour inspection", nil), 1, 1, nil, q, nil)
			if err != nil || exhausted || len(rows) != 1 || rows[0].SegmentID != wantSegment ||
				rows[0].Text != wantText || (rows[0].CompactDisplay != "") != tc.compact || calls != tc.wantCalls {
				t.Fatalf("selected %+v after %d calls, exhausted=%t, err=%v", rows, calls, exhausted, err)
			}
		})
	}
}
