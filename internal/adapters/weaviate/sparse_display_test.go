package weaviate

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRankedGroupCapAllowsInlineDisplay(t *testing.T) {
	const collection = "Passages"
	for _, oversize := range []bool{false, true} {
		t.Run(fmt.Sprintf("oversize=%t", oversize), func(t *testing.T) {
			store := New("http://index.invalid")
			store.noteDisplaySchema(collection, false, true)
			calls := 0
			store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				calls++
				group := req.GetGroupBy()
				if req.GetLimit() != 400 || group.GetNumberOfGroups() != 200 || group.GetObjectsPerGroup() != 2 {
					t.Fatalf("unexpected ranking window: %v", req)
				}
				fields := req.GetProperties().GetNonRefProperties()
				text, compact := slices.Contains(fields, passageText), slices.Contains(fields, compactDisplayProperty)
				if text != (!oversize || calls < 3) || compact != (calls == 1) {
					t.Fatalf("call %d requested properties %v", calls, fields)
				}
				if oversize && text {
					return nil, status.Error(codes.ResourceExhausted, "received message larger than max")
				}
				row := denseSearchResult("match", "version", 0.25)
				props := row.Properties.NonRefProps.Fields
				delete(props, displayPayload)
				if text {
					props[passageText] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: "Matched passage."}}
					props[compactDisplayProperty] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: `{"l":"lead"}`}}
				}
				return &pb.SearchReply{GroupByResults: []*pb.GroupByResult{denseSearchGroup("version", row)}}, nil
			}}
			branch := searchBranch{mode: "semantic", vector: []float32{1}, groupBy: "versionId", groupCount: 200, groupSize: 2}
			rows, err := store.searchRankedPassages(t.Context(), collection, branch, equal(itemKind, segmentKind), 400)
			if err != nil || len(rows) != 1 || rows[0].candidate(true).Score != 0.75 {
				t.Fatalf("unexpected ranked rows %+v: %v", rows, err)
			}
			candidate := rows[0].candidate(true)
			rows[0].attachDisplay(&candidate)
			if oversize {
				if calls != 3 || candidate.Text != "" || candidate.DisplayPayload != nil {
					t.Fatalf("expected metadata-only fallback after 3 calls, got %d calls and %+v", calls, candidate)
				}
			} else if calls != 1 || candidate.Text != "Matched passage." ||
				candidate.DisplayPayload == nil || candidate.DisplayPayload.LeadSegmentID != "lead" {
				t.Fatalf("expected inline display in one call, got %d calls and %+v", calls, candidate)
			}
		})
	}
}

func TestDisplayReadsDeduplicateAcrossConcurrentBatches(t *testing.T) {
	const collection, org = "Passages", "organization"
	ids := make([]displayRowID, 0, 2*displayReadBatch)
	firstBatch := make([]string, displayReadBatch)
	for i := range firstBatch {
		firstBatch[i] = fmt.Sprintf("segment-%d", i)
		ids = append(ids, displayRowID{candidateID{"generation", firstBatch[i]}, "version"})
	}
	last := displayRowID{candidateID: candidateID{"generation", "unique"}}
	ids = append(ids, ids[:displayReadBatch-1]...)
	ids = append(ids, last)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var calls atomic.Int32
	started := make(chan struct{})
	store := New("http://index.invalid")
	store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
		if calls.Add(1) == 2 {
			close(started)
		}
		if req.GetLimit() == displayReadBatch && protoHasContainsAny(req.GetFilters(), "segmentId", firstBatch) {
			select {
			case <-started:
			case <-ctx.Done():
				t.Error("the second batch did not start while the first was in flight")
			}
			return nil, status.Error(codes.Unavailable, "batch unavailable")
		}
		if req.GetLimit() != 1 || !protoHasContainsAny(req.GetFilters(), "segmentId", []string{"unique"}) {
			t.Errorf("expected one deduplicated segment in the last batch: %v", req)
			return nil, status.Error(codes.InvalidArgument, "unexpected display batch")
		}
		row := denseSearchResult("unique", "version", 0)
		row.Properties.NonRefProps.Fields[passageText] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: "Lead passage."}}
		return &pb.SearchReply{Results: []*pb.SearchResult{row}}, nil
	}}
	rows := make(map[displayRowID]itemRow)
	store.readDisplayRows(ctx, collection, org, ids, nil, rows)
	if got := rows[last].Text; calls.Load() != 2 || got != "Lead passage." {
		t.Fatalf("successful batch text = %q after %d calls, want %q after 2", got, calls.Load(), "Lead passage.")
	}
}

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
