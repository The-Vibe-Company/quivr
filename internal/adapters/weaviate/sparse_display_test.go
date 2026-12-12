package weaviate

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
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
		photo     bool
		emptyText bool
		duplicate bool
		oversize  bool
		full      bool
		wantCalls int
	}{
		{name: "complete", compact: true, wantCalls: 1},
		{name: "duplicate snapshot", compact: true, duplicate: true, wantCalls: 3},
		{name: "without compact display", wantCalls: 1},
		{name: "empty passages tie-break without compact display", emptyText: true, wantCalls: 1},
		{name: "duplicate without compact display", duplicate: true, wantCalls: 3},
		{name: "oversize without compact display", oversize: true, wantCalls: 3},
		{name: "full window without compact display", full: true, wantCalls: 3},
		{name: "photo without compact display", photo: true, wantCalls: 1},
		{name: "empty photo passages without compact display", photo: true, emptyText: true, wantCalls: 1},
		{name: "duplicate photo without compact display", photo: true, duplicate: true, wantCalls: 3},
		{name: "oversize photo window", photo: true, oversize: true, wantCalls: 3},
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
				if calls != 1 && (len(sortBy) != 1 || !slices.Equal(sortBy[0].GetPath(), []string{"segmentId"})) {
					t.Fatalf("expected segment-ID order on fallback call %d: %v", calls, req)
				}
				if calls == 1 {
					if len(sortBy) != 0 || slices.Contains(fields, compactDisplayProperty) != tc.compact ||
						!slices.Contains(fields, passageText) || !slices.Contains(fields, "versionId") {
						t.Fatalf("expected unsorted inline passage read in the first window: %v", req)
					}
					if tc.oversize {
						return nil, status.Error(codes.ResourceExhausted, "received message larger than max")
					}
					rows := []*pb.SearchResult{best, first}
					if tc.duplicate {
						rows = append(rows, best)
					}
					if tc.full {
						rows = make([]*pb.SearchResult, req.GetLimit())
						rows[0] = best
						rows[1] = first
						for i := 2; i < len(rows); i++ {
							rows[i] = segment(fmt.Sprintf("m-pad-%03d", i), "filler")
						}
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
			if tc.photo {
				q.Modalities = []string{"image"}
			}
			reader := store.sparsePassages(collection, exactPassageFilter(equal(itemKind, segmentKind)),
				itemPassageTerms("harbour inspection", nil), q, nil)
			rows, exhausted, err := reader.grouped(t.Context(), top, 1, 1, nil)
			if err != nil || exhausted || len(rows) != 1 || rows[0].SegmentID != wantSegment ||
				rows[0].Text != wantText || !rows[0].passageTextRead || (rows[0].CompactDisplay != "") != tc.compact || calls != tc.wantCalls {
				t.Fatalf("selected %+v after %d calls, exhausted=%t, err=%v", rows, calls, exhausted, err)
			}
		})
	}

	t.Run("photo window above small cap still uses ordered inline read", func(t *testing.T) {
		store := New("http://index.invalid")
		store.noteDisplaySchema(collection, false, false)
		top := make([]content.Candidate, maxInlineSparseVersions+1)
		results := make([]*pb.SearchResult, len(top))
		for i := range top {
			ver := fmt.Sprintf("v-%03d", i)
			seg := fmt.Sprintf("s-%03d", i)
			top[i] = content.Candidate{GenerationID: "generation", VersionID: ver}
			results[i] = &pb.SearchResult{Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{
				Fields: map[string]*pb.Value{
					"segmentId":    {Kind: &pb.Value_TextValue{TextValue: seg}},
					"versionId":    {Kind: &pb.Value_TextValue{TextValue: ver}},
					"generationId": {Kind: &pb.Value_TextValue{TextValue: "generation"}},
					passageText:    {Kind: &pb.Value_TextValue{TextValue: ""}},
				},
			}}}
		}
		calls := 0
		store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
			calls++
			sortBy := req.GetSortBy()
			fields := req.GetProperties().GetNonRefProperties()
			if len(sortBy) != 1 || !slices.Equal(sortBy[0].GetPath(), []string{"segmentId"}) ||
				!slices.Contains(fields, passageText) || slices.Contains(fields, compactDisplayProperty) {
				t.Fatalf("expected ordered photo inline read: %v", req)
			}
			return &pb.SearchReply{Results: results}, nil
		}}
		reader := store.sparsePassages(collection, exactPassageFilter(equal(itemKind, segmentKind)),
			itemPassageTerms("harbour", nil), retrieval.Request{Modalities: []string{"image"}}, nil)
		rows, exhausted, err := reader.grouped(t.Context(), top, len(top), len(top), nil)
		if err != nil || exhausted || len(rows) != len(top) || calls != 1 {
			t.Fatalf("selected %d/%d rows after %d calls, exhausted=%t, err=%v", len(rows), len(top), calls, exhausted, err)
		}
		for _, r := range rows {
			if !r.passageTextRead || !r.hasPassageCopy() {
				t.Fatalf("expected passage copy on photo row: %+v", r)
			}
		}
	})
}

func TestLexicalItemSearchAttachesPassageDisplayWithoutCompactSchema(t *testing.T) {
	const (
		richText   = "Harbour inspection teams published the full ferry repair schedule for winter crossings."
		singleText = "Harbour ferry timetable for the northern terminal."
	)
	schema := `{"properties":[` +
		`{"name":"itemKind"},{"name":"recordId"},{"name":"embeddingRevision"},` +
		`{"name":"passageText"},{"name":"versionId"},{"name":"body"},{"name":"body_folded"}]}`

	mkSegment := func(seg, ver, text string, withText bool) *pb.SearchResult {
		fields := map[string]*pb.Value{
			"segmentId":    {Kind: &pb.Value_TextValue{TextValue: seg}},
			"generationId": {Kind: &pb.Value_TextValue{TextValue: "generation"}},
			"versionId":    {Kind: &pb.Value_TextValue{TextValue: ver}},
			itemKind:       {Kind: &pb.Value_TextValue{TextValue: segmentKind}},
		}
		if withText {
			fields[passageText] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: text}}
		}
		return &pb.SearchResult{Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: fields}}}
	}
	mkItem := func(ver string, score float32) *pb.SearchResult {
		return &pb.SearchResult{
			Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: map[string]*pb.Value{
				"generationId": {Kind: &pb.Value_TextValue{TextValue: "generation"}},
				"versionId":    {Kind: &pb.Value_TextValue{TextValue: ver}},
			}}},
			Metadata: &pb.MetadataResult{ScorePresent: true, Score: score},
		}
	}

	type wantCandidate struct {
		segment string
		version string
		score   float64
		text    string
	}

	for _, tc := range []struct {
		name             string
		groupBy          string
		oversize         bool
		wantPassageCalls int
		wantDisplayReads int
		want             []wantCandidate
	}{
		{
			name:             "grouped inline small window",
			groupBy:          "record",
			wantPassageCalls: 1,
			wantDisplayReads: 0,
			want: []wantCandidate{
				{segment: "z-rich", version: "v-multi", score: 4, text: richText},
				{segment: "s-single", version: "v-single", score: 3, text: singleText},
				{segment: "a-img", version: "v-img", score: 2, text: ""},
			},
		},
		{
			name:             "grouped oversize fallback reads display rows",
			groupBy:          "record",
			oversize:         true,
			wantPassageCalls: 4,
			wantDisplayReads: 1,
			want: []wantCandidate{
				{segment: "z-rich", version: "v-multi", score: 4, text: richText},
				{segment: "s-single", version: "v-single", score: 3, text: singleText},
				{segment: "a-img", version: "v-img", score: 2, text: ""},
			},
		},
		{
			name:             "ungrouped reads display rows without compact schema",
			groupBy:          "",
			wantPassageCalls: 2,
			wantDisplayReads: 1,
			want: []wantCandidate{
				{segment: "a-footer", version: "v-multi", score: 4, text: "Page 1"},
				{segment: "z-rich", version: "v-multi", score: 4, text: richText},
				{segment: "s-single", version: "v-single", score: 3, text: singleText},
				{segment: "a-img", version: "v-img", score: 2, text: ""},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := New("http://index.invalid")
			store.Client.Transport = &schemaCountingTransport{schema: schema}

			allPassages := []struct {
				seg, ver, text string
			}{
				// Reverse order within v-multi and v-img to verify passageOrder tie-breaking.
				{seg: "z-rich", ver: "v-multi", text: richText},
				{seg: "a-footer", ver: "v-multi", text: "Page 1"},
				{seg: "s-single", ver: "v-single", text: singleText},
				{seg: "z-img", ver: "v-img", text: ""},
				{seg: "a-img", ver: "v-img", text: ""},
			}
			// Grouped mode picks one best passage per version; ungrouped includes every returned passage.
			if tc.groupBy == "" {
				allPassages = allPassages[:4]
				allPassages[3] = struct{ seg, ver, text string }{seg: "a-img", ver: "v-img", text: ""}
			}

			var passageCalls, displayReads atomic.Int32
			var failedInline atomic.Bool
			store.grpc = denseSearchClient{search: func(req *pb.SearchRequest) (*pb.SearchReply, error) {
				fields := req.GetProperties().GetNonRefProperties()
				if slices.Contains(fields, compactDisplayProperty) || slices.Contains(fields, displayPayload) {
					return nil, fmt.Errorf("unexpected optional display fields on legacy schema: %v", fields)
				}
				if req.GetBm25Search() != nil {
					return &pb.SearchReply{Results: []*pb.SearchResult{
						mkItem("v-multi", 4),
						mkItem("v-single", 3),
						mkItem("v-img", 2),
					}}, nil
				}
				passageCalls.Add(1)
				withText := slices.Contains(fields, passageText)
				hasSegFilter := protoHasFilterProperty(req.GetFilters(), "segmentId")
				if withText && hasSegFilter && len(req.GetSortBy()) == 0 {
					displayReads.Add(1)
				}
				if tc.oversize && withText && len(req.GetSortBy()) == 0 && !hasSegFilter && failedInline.CompareAndSwap(false, true) {
					return nil, status.Error(codes.ResourceExhausted, "received message larger than max")
				}
				var out []*pb.SearchResult
				for _, p := range allPassages {
					if hasSegFilter && !protoFilterMatchesValue(req.GetFilters(), "segmentId", p.seg) {
						continue
					}
					out = append(out, mkSegment(p.seg, p.ver, p.text, withText))
				}
				if len(req.GetSortBy()) == 1 && slices.Equal(req.GetSortBy()[0].GetPath(), []string{"segmentId"}) {
					slices.SortFunc(out, func(a, b *pb.SearchResult) int {
						sa := a.GetProperties().GetNonRefProps().GetFields()["segmentId"].GetTextValue()
						sb := b.GetProperties().GetNonRefProps().GetFields()["segmentId"].GetTextValue()
						if sa < sb {
							return -1
						}
						if sa > sb {
							return 1
						}
						return 0
					})
				}
				return &pb.SearchReply{Results: out}, nil
			}}

			gen := content.Generation{
				ID:                    "generation",
				Collection:            InitialCollection,
				ItemKeywordsProjected: true,
				Fields: []corpus.Field{
					{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Analyzer: "folded"},
				},
			}
			hits, err := store.Search(t.Context(),
				[]retrieval.Route{{CorpusID: "corpus", Generation: gen}},
				corpus.Scope{Organization: "organization", Corpora: []string{"corpus"}},
				retrieval.Request{Query: "harbour inspection", Mode: "lexical", GroupBy: tc.groupBy, K: 10},
			)
			if err != nil {
				t.Fatalf("lexical search failed: %v", err)
			}
			if gotPassage, gotDisplay := int(passageCalls.Load()), int(displayReads.Load()); gotPassage != tc.wantPassageCalls || gotDisplay != tc.wantDisplayReads {
				t.Fatalf("passage calls = %d (want %d), display reads = %d (want %d)",
					gotPassage, tc.wantPassageCalls, gotDisplay, tc.wantDisplayReads)
			}
			if len(hits) != len(tc.want) {
				t.Fatalf("got %d hits (%+v), want %d", len(hits), hits, len(tc.want))
			}
			for i, w := range tc.want {
				h := hits[i]
				d := h.DisplayPayload
				if h.SegmentID != w.segment || h.VersionID != w.version || h.Score != w.score || h.Text != w.text ||
					d == nil || !d.Compact || d.VersionID != w.version {
					t.Fatalf("hit[%d] = %+v (display=%+v), want segment=%s version=%s score=%v text=%q",
						i, h, d, w.segment, w.version, w.score, w.text)
				}
			}
		})
	}
}

func protoHasFilterProperty(f *pb.Filters, prop string) bool {
	if f == nil {
		return false
	}
	if f.GetTarget().GetProperty() == prop {
		return true
	}
	for _, sub := range f.GetFilters() {
		if protoHasFilterProperty(sub, prop) {
			return true
		}
	}
	return false
}

func protoFilterMatchesValue(f *pb.Filters, prop, value string) bool {
	if f == nil {
		return false
	}
	if f.GetTarget().GetProperty() == prop {
		if f.GetOperator() == pb.Filters_OPERATOR_EQUAL && f.GetValueText() == value {
			return true
		}
		if f.GetOperator() == pb.Filters_OPERATOR_CONTAINS_ANY && slices.Contains(f.GetValueTextArray().GetValues(), value) {
			return true
		}
	}
	for _, sub := range f.GetFilters() {
		if protoFilterMatchesValue(sub, prop, value) {
			return true
		}
	}
	return false
}
