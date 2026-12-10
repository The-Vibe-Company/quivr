package weaviate

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// This file drives Store.Search against an in-memory index that evaluates
// gRPC filters the way Weaviate does: every filter leaf loads its whole
// posting list (NotEqual and Not load the inverse), And intersects, Or
// unions, sortBy orders and limit cuts. It records each request so tests
// can check what reaches the server, and it counts the posting entries each
// request loads so benchmarks can report the server-side filter cost. It
// uses only APIs that predate the version-pinned scans, so the benchmarks
// run unchanged on the base branch for paired measurements.

const (
	weaviateScalePerfRichText  = "Harbour ferry inspection schedule for the northern crossing with repair notes and harbour staffing."
	weaviateScalePerfPlainText = "General notes about the regional timetable and other maintenance updates for depot staff members."
	weaviateScalePerfLeakText  = "Harbour ferry harbour ferry harbour inspection harbour crossing harbour repair harbour schedule."
)

type weaviateScalePerfObject struct {
	props    map[string][]string
	bm25     float32
	distance float32
	vector   bool
}

type weaviateScalePerfRequest struct {
	leaves    []string
	sorted    bool
	text      bool
	limit     int
	returned  int
	textBytes int
	postings  int
	bm25      bool
	vector    bool
	grouped   bool
}

func (r weaviateScalePerfRequest) pinned() bool {
	return !r.bm25 && !r.vector && (slices.Contains(r.leaves, "versionId") || slices.Contains(r.leaves, "segmentId"))
}

type weaviateScalePerfIndex struct {
	pb.WeaviateClient
	objects  []weaviateScalePerfObject
	postings map[string]map[string][]int32
	mu       sync.Mutex
	requests []weaviateScalePerfRequest
}

func weaviateScalePerfNewIndex(objects []weaviateScalePerfObject) *weaviateScalePerfIndex {
	ix := &weaviateScalePerfIndex{objects: objects, postings: map[string]map[string][]int32{}}
	for doc, object := range objects {
		for field, values := range object.props {
			byValue := ix.postings[field]
			if byValue == nil {
				byValue = map[string][]int32{}
				ix.postings[field] = byValue
			}
			for _, value := range values {
				byValue[value] = append(byValue[value], int32(doc))
			}
		}
	}
	return ix
}

func (ix *weaviateScalePerfIndex) reset() []weaviateScalePerfRequest {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	out := ix.requests
	ix.requests = nil
	return out
}

func weaviateScalePerfIntersect(a, b []int32) []int32 {
	out := make([]int32, 0, min(len(a), len(b)))
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

func weaviateScalePerfUnion(lists ...[]int32) []int32 {
	var out []int32
	for _, list := range lists {
		out = append(out, list...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (ix *weaviateScalePerfIndex) complement(list []int32) []int32 {
	out := make([]int32, 0, len(ix.objects)-len(list))
	j := 0
	for doc := range int32(len(ix.objects)) {
		if j < len(list) && list[j] == doc {
			j++
			continue
		}
		out = append(out, doc)
	}
	return out
}

func weaviateScalePerfFilterValue(f *pb.Filters) []string {
	switch v := f.GetTestValue().(type) {
	case *pb.Filters_ValueText:
		return []string{v.ValueText}
	case *pb.Filters_ValueBoolean:
		return []string{strconv.FormatBool(v.ValueBoolean)}
	case *pb.Filters_ValueTextArray:
		return v.ValueTextArray.GetValues()
	}
	panic("weaviate scale fake: unsupported filter value " + f.String())
}

// eval returns the sorted matching documents and adds the posting entries it
// loads to cost. Weaviate materializes every leaf before it intersects.
func (ix *weaviateScalePerfIndex) eval(f *pb.Filters, cost *int, leaves *[]string) []int32 {
	switch f.GetOperator() {
	case pb.Filters_OPERATOR_AND:
		var out []int32
		for i, child := range f.GetFilters() {
			list := ix.eval(child, cost, leaves)
			if i == 0 {
				out = list
			} else {
				out = weaviateScalePerfIntersect(out, list)
			}
		}
		return out
	case pb.Filters_OPERATOR_OR:
		lists := make([][]int32, 0, len(f.GetFilters()))
		for _, child := range f.GetFilters() {
			lists = append(lists, ix.eval(child, cost, leaves))
		}
		return weaviateScalePerfUnion(lists...)
	case pb.Filters_OPERATOR_NOT:
		*cost += len(ix.objects)
		return ix.complement(ix.eval(f.GetFilters()[0], cost, leaves))
	}
	field := f.GetTarget().GetProperty()
	*leaves = append(*leaves, field)
	byValue := ix.postings[field]
	switch f.GetOperator() {
	case pb.Filters_OPERATOR_EQUAL:
		list := byValue[weaviateScalePerfFilterValue(f)[0]]
		*cost += len(list)
		return list
	case pb.Filters_OPERATOR_NOT_EQUAL:
		*cost += len(ix.objects)
		return ix.complement(byValue[weaviateScalePerfFilterValue(f)[0]])
	case pb.Filters_OPERATOR_CONTAINS_ANY:
		var lists [][]int32
		for _, value := range weaviateScalePerfFilterValue(f) {
			lists = append(lists, byValue[value])
			*cost += len(byValue[value])
		}
		return weaviateScalePerfUnion(lists...)
	case pb.Filters_OPERATOR_GREATER_THAN_EQUAL:
		floor := weaviateScalePerfFilterValue(f)[0]
		var lists [][]int32
		for value, list := range byValue {
			if value >= floor {
				lists = append(lists, list)
				*cost += len(list)
			}
		}
		return weaviateScalePerfUnion(lists...)
	}
	panic("weaviate scale fake: unsupported filter " + f.GetOperator().String())
}

func (ix *weaviateScalePerfIndex) first(doc int32, field string) string {
	if values := ix.objects[doc].props[field]; len(values) > 0 {
		return values[0]
	}
	return ""
}

func (ix *weaviateScalePerfIndex) result(doc int32, names []string, record *weaviateScalePerfRequest) *pb.SearchResult {
	fields := make(map[string]*pb.Value, len(names))
	for _, name := range names {
		values, ok := ix.objects[doc].props[name]
		if !ok {
			continue
		}
		if name == modalitiesProperty {
			fields[name] = &pb.Value{Kind: &pb.Value_ListValue{ListValue: &pb.ListValue{Kind: &pb.ListValue_TextValues{TextValues: &pb.TextValues{Values: values}}}}}
			continue
		}
		fields[name] = &pb.Value{Kind: &pb.Value_TextValue{TextValue: values[0]}}
		if name == passageText {
			record.textBytes += len(values[0])
		}
	}
	return &pb.SearchResult{Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: fields}}, Metadata: &pb.MetadataResult{}}
}

func (ix *weaviateScalePerfIndex) Search(_ context.Context, req *pb.SearchRequest, _ ...grpc.CallOption) (*pb.SearchReply, error) {
	record := weaviateScalePerfRequest{
		limit: int(req.GetLimit()), sorted: len(req.GetSortBy()) > 0,
		bm25: req.GetBm25Search() != nil, vector: req.GetNearVector() != nil, grouped: req.GetGroupBy() != nil,
	}
	names := req.GetProperties().GetNonRefProperties()
	record.text = slices.Contains(names, passageText)
	var docs []int32
	if req.GetFilters() != nil {
		docs = ix.eval(req.GetFilters(), &record.postings, &record.leaves)
	} else {
		docs = make([]int32, len(ix.objects))
		for i := range docs {
			docs[i] = int32(i)
		}
	}
	reply := &pb.SearchReply{}
	switch {
	case record.bm25:
		docs = slices.DeleteFunc(docs, func(doc int32) bool { return ix.objects[doc].bm25 <= 0 })
		slices.SortStableFunc(docs, func(a, b int32) int { return cmp.Compare(ix.objects[b].bm25, ix.objects[a].bm25) })
		docs = docs[:min(len(docs), record.limit)]
		for _, doc := range docs {
			r := ix.result(doc, names, &record)
			r.Metadata.Score, r.Metadata.ScorePresent = ix.objects[doc].bm25, true
			reply.Results = append(reply.Results, r)
		}
	case record.vector:
		docs = slices.DeleteFunc(docs, func(doc int32) bool { return !ix.objects[doc].vector })
		slices.SortStableFunc(docs, func(a, b int32) int { return cmp.Compare(ix.objects[a].distance, ix.objects[b].distance) })
		docs = docs[:min(len(docs), record.limit)]
		withDistance := func(doc int32) *pb.SearchResult {
			r := ix.result(doc, names, &record)
			r.Metadata.Distance, r.Metadata.DistancePresent = ix.objects[doc].distance, true
			return r
		}
		group := req.GetGroupBy()
		if group == nil {
			for _, doc := range docs {
				reply.Results = append(reply.Results, withDistance(doc))
			}
			break
		}
		byName := map[string]*pb.GroupByResult{}
		for _, doc := range docs {
			name := ix.first(doc, group.GetPath()[0])
			g := byName[name]
			if g == nil {
				if len(reply.GroupByResults) == int(group.GetNumberOfGroups()) {
					continue
				}
				g = &pb.GroupByResult{Name: name}
				byName[name] = g
				reply.GroupByResults = append(reply.GroupByResults, g)
			}
			if len(g.Objects) < int(group.GetObjectsPerGroup()) {
				g.Objects = append(g.Objects, withDistance(doc))
			}
		}
	default:
		if sorts := req.GetSortBy(); len(sorts) > 0 {
			field := sorts[0].GetPath()[0]
			slices.SortStableFunc(docs, func(a, b int32) int { return cmp.Compare(ix.first(a, field), ix.first(b, field)) })
		}
		docs = docs[:min(len(docs), record.limit)]
		for _, doc := range docs {
			reply.Results = append(reply.Results, ix.result(doc, names, &record))
		}
	}
	record.returned = len(reply.GetResults()) + len(reply.GetGroupByResults())
	ix.mu.Lock()
	ix.requests = append(ix.requests, record)
	ix.mu.Unlock()
	return reply, nil
}

// weaviateScalePerfNoise adds objects that share the pinned Versions' posting
// lists but that the server-side kind, modality, organization or visibility
// clauses exclude. Each carries text that would win passage selection if it
// leaked into the answer.
type weaviateScalePerfNoise struct {
	images       int  // image segments that sort before the text passages
	vectors      bool // legacy vector objects duplicating each text passage
	kindless     bool // a legacy object without an object kind
	foreign      bool // a segment of another organization (shared collection)
	hidden       bool // a segment of a denied namespace and a restricted record
	imageLeakTxt bool // image segments carry passage text
}

type weaviateScalePerfCorpus struct {
	versions, passages int
	tenant             bool
	noise              weaviateScalePerfNoise
}

func (c weaviateScalePerfCorpus) collection() string {
	if c.tenant {
		return InitialCollection
	}
	return "ScalePerfPassages"
}

func (c weaviateScalePerfCorpus) objects() []weaviateScalePerfObject {
	out := make([]weaviateScalePerfObject, 0, c.versions*(2+c.passages))
	for i := range c.versions {
		version := fmt.Sprintf("v%06d", i)
		base := func(kind, segment, text, modality string) map[string][]string {
			props := map[string][]string{
				"organization": {"organization"}, "corpusId": {"corpus"}, "generationId": {"generation"},
				"versionId": {version}, "recordId": {"r" + version}, sourceNamespaceProperty: {"public"},
			}
			if kind != "" {
				props[itemKind] = []string{kind}
			}
			if segment != "" {
				props["segmentId"] = []string{segment}
			}
			if text != "" {
				props[passageText] = []string{text}
			}
			if modality != "" {
				props[modalityProperty] = []string{modality}
			}
			return props
		}
		anchor := base("item", "", "", "")
		anchor[modalitiesProperty] = []string{"image", "text"}
		// Unique descending BM25 scores give every Version a fixed rank.
		out = append(out, weaviateScalePerfObject{props: anchor, bm25: float32(c.versions - i)})
		for k := range c.noise.images {
			text := ""
			if c.noise.imageLeakTxt {
				text = weaviateScalePerfLeakText
			}
			out = append(out, weaviateScalePerfObject{props: base(segmentKind, fmt.Sprintf("%s-a%03d", version, k), text, "image")})
		}
		if c.noise.kindless {
			out = append(out, weaviateScalePerfObject{props: base("", version+"-k000", weaviateScalePerfLeakText, "text")})
		}
		if c.noise.foreign && !c.tenant {
			foreign := base(segmentKind, version+"-b000", weaviateScalePerfLeakText, "text")
			foreign["organization"] = []string{"other-organization"}
			out = append(out, weaviateScalePerfObject{props: foreign})
		}
		if c.noise.hidden {
			denied := base(segmentKind, version+"-c000", weaviateScalePerfLeakText, "text")
			denied[sourceNamespaceProperty] = []string{"private"}
			restricted := base(segmentKind, version+"-d000", weaviateScalePerfLeakText, "text")
			restricted[recordACLRestrictedProperty] = []string{"true"}
			out = append(out, weaviateScalePerfObject{props: denied}, weaviateScalePerfObject{props: restricted})
		}
		for j := range c.passages {
			text := weaviateScalePerfPlainText
			if j == i%c.passages {
				text = weaviateScalePerfRichText
			}
			segment := fmt.Sprintf("%s-t%03d", version, j)
			out = append(out, weaviateScalePerfObject{props: base(segmentKind, segment, text, "text")})
			if c.noise.vectors {
				out = append(out, weaviateScalePerfObject{props: base("vector", segment, text, "text")})
			}
		}
	}
	return out
}

type weaviateScalePerfResolver struct{}

func (weaviateScalePerfResolver) Sources(context.Context, string, string, []string) (visibility.Sources, error) {
	return visibility.Sources{Revision: 1, Allowed: []string{"public"}}, nil
}

func (weaviateScalePerfResolver) Current(context.Context, string, map[string]int64) (bool, error) {
	return true, nil
}

func (weaviateScalePerfResolver) SourceVersions(context.Context, string, string, []string, int) ([]string, error) {
	return nil, nil
}

const weaviateScalePerfSchema = `{"properties":[{"name":"itemKind"},{"name":"recordId"},{"name":"embeddingRevision"},` +
	`{"name":"passageText"},{"name":"catalogAcceptedAt"},{"name":"catalogIndexed"},{"name":"versionId"},` +
	`{"name":"modality"},{"name":"modalities"},{"name":"regionLabel"},{"name":"sourceNamespace"},` +
	`{"name":"recordAcl"},{"name":"recordAclRestricted"},{"name":"projectionPlugin"}]}`

func weaviateScalePerfStore(ix *weaviateScalePerfIndex) *Store {
	store := New("http://index.invalid")
	store.Client.Transport = &schemaCountingTransport{schema: weaviateScalePerfSchema}
	store.grpc = ix
	store.Visibility = weaviateScalePerfResolver{}
	return store
}

func weaviateScalePerfSearch(ctx context.Context, store *Store, c weaviateScalePerfCorpus, q retrieval.Request) ([]content.Candidate, error) {
	g := content.Generation{ID: "generation", Collection: c.collection(), ItemKeywordsProjected: true, ModalityProjected: true}
	routes := []retrieval.Route{{CorpusID: "corpus", Generation: g}}
	return store.Search(ctx, routes, corpus.Scope{Organization: "organization", Corpora: []string{"corpus"}}, q)
}

type weaviateScalePerfHit struct {
	Segment, Version, Text string
	Score                  float64
}

func weaviateScalePerfHits(hits []content.Candidate) []weaviateScalePerfHit {
	out := make([]weaviateScalePerfHit, len(hits))
	for i, h := range hits {
		out[i] = weaviateScalePerfHit{Segment: h.SegmentID, Version: h.VersionID, Text: h.Text, Score: h.Score}
	}
	return out
}

// Owns the parity of version-pinned passage scans: objects that the server
// used to exclude through the kind and modality clauses (item anchors,
// legacy vector duplicates, kindless objects, other modalities), and objects
// that the retained organization and visibility clauses exclude, must not
// change a lexical answer, including when they crowd the scan windows and
// when one Version alone fills the shared window.
func TestWeaviateScalePerfPinnedPassageScansMatchServerFilteredCorpus(t *testing.T) {
	everything := weaviateScalePerfNoise{images: 2, vectors: true, kindless: true, foreign: true, hidden: true, imageLeakTxt: true}
	for _, tc := range []struct {
		name    string
		corpus  weaviateScalePerfCorpus
		request retrieval.Request
		acl     bool
		crowded bool
	}{
		{name: "grouped shared collection", corpus: weaviateScalePerfCorpus{versions: 80, passages: 12, noise: everything},
			request: retrieval.Request{K: retrieval.CandidateLimit, Limit: retrieval.MaxLimit}, acl: true},
		{name: "grouped tenant", corpus: weaviateScalePerfCorpus{versions: 80, passages: 12, tenant: true, noise: everything},
			request: retrieval.Request{K: retrieval.CandidateLimit, Limit: retrieval.MaxLimit}, acl: true},
		{name: "grouped small window", corpus: weaviateScalePerfCorpus{versions: 12, passages: 3, noise: everything},
			request: retrieval.Request{K: 10}},
		{name: "ungrouped", corpus: weaviateScalePerfCorpus{versions: 40, passages: 6, noise: everything},
			request: retrieval.Request{K: 30}, acl: true},
		{name: "no modality filter", corpus: weaviateScalePerfCorpus{versions: 40, passages: 6,
			noise: weaviateScalePerfNoise{vectors: true, kindless: true, foreign: true, hidden: true}},
			request: retrieval.Request{K: 30, Limit: 20}},
		// Image segments sort first and fill every widened window, so each
		// pinned scan must fall back to the exact query.
		{name: "image segments crowd the windows", corpus: weaviateScalePerfCorpus{versions: 30, passages: 4,
			noise: weaviateScalePerfNoise{images: 40, imageLeakTxt: true}},
			request: retrieval.Request{K: 30, Limit: 20}, crowded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grouped := tc.name != "ungrouped"
			q := tc.request
			q.Query, q.Mode = "harbour ferry inspection", "lexical"
			q.SourceNamespaces = []string{"public"}
			if grouped {
				q.GroupBy = "record"
			}
			if tc.name != "no modality filter" {
				q.Modalities = []string{"text"}
			}
			ctx := t.Context()
			if tc.acl {
				ctx = visibility.WithPrincipals(ctx, []string{"user:reader"})
			}
			clean := tc.corpus
			clean.noise = weaviateScalePerfNoise{}
			want, err := weaviateScalePerfSearch(ctx, weaviateScalePerfStore(weaviateScalePerfNewIndex(clean.objects())), clean, q)
			if err != nil || len(want) == 0 {
				t.Fatalf("clean corpus search = %d hits, %v", len(want), err)
			}
			noisy := weaviateScalePerfNewIndex(tc.corpus.objects())
			got, err := weaviateScalePerfSearch(ctx, weaviateScalePerfStore(noisy), tc.corpus, q)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(weaviateScalePerfHits(got), weaviateScalePerfHits(want)) {
				t.Fatalf("noisy corpus answer differs from the server-filtered answer\n got: %+v\nwant: %+v",
					weaviateScalePerfHits(got), weaviateScalePerfHits(want))
			}
			exact := 0
			for _, r := range noisy.reset() {
				if r.pinned() && slices.Contains(r.leaves, itemKind) {
					exact++
				}
			}
			// Legacy vector duplicates can also crowd a window; only the
			// crowded case is built to require the exact scans.
			if tc.crowded && exact == 0 {
				t.Fatal("crowded windows answered without the exact fallback scan")
			}
		})
	}
}

// Owns the server filter shape of version-pinned passage scans: no
// corpus-wide object kind or modality clause, while the organization,
// visibility and modality-independent clauses stay on the server.
func TestWeaviateScalePerfPinnedScansSkipCorpusWideKindAndModalityClauses(t *testing.T) {
	for _, tenant := range []bool{false, true} {
		t.Run("tenant="+strconv.FormatBool(tenant), func(t *testing.T) {
			c := weaviateScalePerfCorpus{versions: 80, passages: 12, tenant: tenant}
			ix := weaviateScalePerfNewIndex(c.objects())
			ctx := visibility.WithPrincipals(t.Context(), []string{"user:reader"})
			hits, err := weaviateScalePerfSearch(ctx, weaviateScalePerfStore(ix), c, retrieval.Request{
				Query: "harbour ferry inspection", Mode: "lexical", GroupBy: "record", Modalities: []string{"text"},
				SourceNamespaces: []string{"public"}, K: retrieval.CandidateLimit, Limit: retrieval.MaxLimit,
			})
			if err != nil || len(hits) == 0 {
				t.Fatalf("search = %d hits, %v", len(hits), err)
			}
			for _, h := range hits {
				if h.Text != "" && h.Text != weaviateScalePerfRichText {
					t.Fatalf("hit %s selected %q, want the query-matching passage", h.SegmentID, h.Text)
				}
			}
			pinned := 0
			for _, r := range ix.reset() {
				if !r.pinned() {
					continue
				}
				pinned++
				if slices.Contains(r.leaves, itemKind) || slices.Contains(r.leaves, modalityProperty) {
					t.Fatalf("pinned scan loads corpus-wide clauses: leaves %v", r.leaves)
				}
				required := []string{sourceNamespaceProperty, recordACLRestrictedProperty}
				if !tenant {
					required = append(required, "organization", "corpusId", "generationId")
				}
				for _, leaf := range required {
					if !slices.Contains(r.leaves, leaf) {
						t.Fatalf("pinned scan dropped the %s clause: leaves %v", leaf, r.leaves)
					}
				}
			}
			if pinned == 0 {
				t.Fatal("search issued no version-pinned passage scan")
			}
		})
	}
}

// Owns the speculative inline window bound: past 25 top versions the first
// pinned read is the metadata scan, never an unsorted read of every passage
// text that a long-document corpus overflows and discards.
func TestWeaviateScalePerfLargeTopWindowsSkipSpeculativeTextReads(t *testing.T) {
	for _, tc := range []struct {
		versions   int
		wantInline bool
	}{{versions: 25, wantInline: true}, {versions: 26}, {versions: 60}} {
		t.Run(strconv.Itoa(tc.versions), func(t *testing.T) {
			c := weaviateScalePerfCorpus{versions: tc.versions, passages: 12, tenant: true}
			ix := weaviateScalePerfNewIndex(c.objects())
			hits, err := weaviateScalePerfSearch(t.Context(), weaviateScalePerfStore(ix), c, retrieval.Request{
				Query: "harbour ferry inspection", Mode: "lexical", GroupBy: "record",
				K: retrieval.CandidateLimit, Limit: min(tc.versions, retrieval.MaxLimit),
			})
			if err != nil || len(hits) != tc.versions {
				t.Fatalf("search = %d hits, %v", len(hits), err)
			}
			for _, r := range ix.reset() {
				if !r.pinned() {
					continue
				}
				if inline := r.text && !r.sorted; inline != tc.wantInline {
					t.Fatalf("first pinned scan inline = %t (text %t, sorted %t), want %t", inline, r.text, r.sorted, tc.wantInline)
				}
				break
			}
		})
	}
}

// weaviateScalePerfDenseCorpus gives each Version one passage at an RQ-8
// style quantized distance: distance level levels[i] for Version i.
func weaviateScalePerfDenseCorpus(levels []int) []weaviateScalePerfObject {
	out := make([]weaviateScalePerfObject, 0, len(levels))
	for i, level := range levels {
		version := fmt.Sprintf("v%06d", i)
		out = append(out, weaviateScalePerfObject{
			props: map[string][]string{
				"organization": {"organization"}, "corpusId": {"corpus"}, "generationId": {"generation"},
				"versionId": {version}, "segmentId": {version + "-t000"},
				itemKind: {segmentKind}, passageText: {weaviateScalePerfRichText},
			},
			vector: true, distance: float32(level) / 256,
		})
	}
	return out
}

// weaviateScalePerfTiedLevels returns n distance levels ranked by index where
// each listed rank shares the level of the rank after it.
func weaviateScalePerfTiedLevels(n int, tiedWithNext ...int) []int {
	levels := make([]int, n)
	level := 1
	for i := range levels {
		levels[i] = level
		if !slices.Contains(tiedWithNext, i) {
			level++
		}
	}
	return levels
}

// Owns when native grouping falls back to the ungrouped read on equal
// quantized distances through Store.Search: ties strictly inside the
// retained groups keep the single grouped read, ties that can cross the
// top-K or worst retained cutoff still read the raw window, and every answer
// equals the deterministic order of the raw window.
func TestWeaviateScalePerfGroupedDenseFallsBackOnlyOnCutoffTies(t *testing.T) {
	const k = 60 // semantic grouped depth 120: groups at ranks 0..119
	interior := []int{0, 2, 10, 30, 57, 61, 80, 117}
	for _, tc := range []struct {
		name      string
		mode      string
		tied      []int
		shared    bool // a shared collection skips the tenant first-window check
		wantCalls int
	}{
		{name: "interior ties", mode: "semantic", tied: interior, wantCalls: 1},
		{name: "worst tie below the semantic top K", mode: "semantic", tied: append(slices.Clone(interior), 118), wantCalls: 1},
		{name: "tie across the top-K cutoff", mode: "semantic", tied: append(slices.Clone(interior), k-1), wantCalls: 2},
		{name: "worst tie in a fused pool", mode: "hybrid", tied: append(slices.Clone(interior), 118), shared: true, wantCalls: 2},
		{name: "interior ties in a fused pool", mode: "hybrid", tied: interior, shared: true, wantCalls: 1},
		{name: "worst tie in a tenant's fused pool", mode: "hybrid", tied: append(slices.Clone(interior), 118), wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			levels := weaviateScalePerfTiedLevels(200, tc.tied...)
			ix := weaviateScalePerfNewIndex(weaviateScalePerfDenseCorpus(levels))
			c := weaviateScalePerfCorpus{tenant: !tc.shared}
			hits, err := weaviateScalePerfSearch(t.Context(), weaviateScalePerfStore(ix), c, retrieval.Request{
				Query: "harbour", Mode: tc.mode, Vector: []float32{1}, GroupBy: "record", K: k,
				Hybrid: &retrieval.HybridOptions{Alpha: 1, Fusion: retrieval.FusionRelativeScore},
			})
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			for _, r := range ix.reset() {
				if r.vector {
					calls++
				}
			}
			if calls != tc.wantCalls {
				t.Fatalf("dense calls = %d, want %d", calls, tc.wantCalls)
			}
			if tc.mode != "semantic" {
				return
			}
			// The raw window ranks Versions by distance; Go breaks ties by
			// segment ID, which follows the Version index here.
			got := make([]string, len(hits))
			for i, h := range hits {
				got[i] = h.VersionID
			}
			want := make([]string, k)
			for i := range want {
				want[i] = fmt.Sprintf("v%06d", i)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("semantic hits = %v, want %v", got, want)
			}
		})
	}
}

// Owns concurrent use of one Store by pinned scans, their exact fallbacks
// and native grouping: answers equal the sequential answers under -race.
func TestWeaviateScalePerfConcurrentSearchesMatchSequential(t *testing.T) {
	c := weaviateScalePerfCorpus{versions: 60, passages: 8, noise: weaviateScalePerfNoise{images: 1, vectors: true, kindless: true, imageLeakTxt: true}}
	store := weaviateScalePerfStore(weaviateScalePerfNewIndex(c.objects()))
	requests := []retrieval.Request{
		{Query: "harbour ferry", Mode: "lexical", GroupBy: "record", Modalities: []string{"text"}, K: retrieval.CandidateLimit, Limit: retrieval.MaxLimit},
		{Query: "harbour ferry", Mode: "lexical", Modalities: []string{"text"}, K: 40},
		{Query: "harbour ferry", Mode: "lexical", GroupBy: "record", Modalities: []string{"text"}, K: 20},
	}
	want := make([][]weaviateScalePerfHit, len(requests))
	for i, q := range requests {
		hits, err := weaviateScalePerfSearch(t.Context(), store, c, q)
		if err != nil {
			t.Fatal(err)
		}
		want[i] = weaviateScalePerfHits(hits)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8*len(requests))
	for range 8 {
		for i, q := range requests {
			wg.Go(func() {
				hits, err := weaviateScalePerfSearch(t.Context(), store, c, q)
				if err == nil && !slices.Equal(weaviateScalePerfHits(hits), want[i]) {
					err = fmt.Errorf("request %d answer changed under concurrency", i)
				}
				if err != nil {
					errs <- err
				}
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// BenchmarkWeaviateScalePerfLexicalGroupedSearch measures a grouped lexical
// search with a text modality filter over long documents (12 passages per
// Version, 60 top Versions): latency in the fake, requests, the posting
// entries that version-pinned passage scans load on the server, and the
// passage text bytes transferred.
func BenchmarkWeaviateScalePerfLexicalGroupedSearch(b *testing.B) {
	for _, versions := range []int{2_000, 20_000} {
		b.Run("versions="+strconv.Itoa(versions), func(b *testing.B) {
			c := weaviateScalePerfCorpus{versions: versions, passages: 12, tenant: true, noise: weaviateScalePerfNoise{images: 1}}
			ix := weaviateScalePerfNewIndex(c.objects())
			store := weaviateScalePerfStore(ix)
			q := retrieval.Request{
				Query: "harbour ferry inspection", Mode: "lexical", GroupBy: "record", Modalities: []string{"text"},
				K: retrieval.CandidateLimit, Limit: retrieval.MaxLimit,
			}
			var requests, pinnedPostings, textBytes int
			ix.reset()
			for b.Loop() {
				if _, err := weaviateScalePerfSearch(b.Context(), store, c, q); err != nil {
					b.Fatal(err)
				}
				for _, r := range ix.reset() {
					requests++
					textBytes += r.textBytes
					if r.pinned() {
						pinnedPostings += r.postings
					}
				}
			}
			b.ReportMetric(float64(requests)/float64(b.N), "rpcs/op")
			b.ReportMetric(float64(pinnedPostings)/float64(b.N), "pinned-postings/op")
			b.ReportMetric(float64(textBytes)/float64(b.N), "text-bytes/op")
		})
	}
}

// BenchmarkWeaviateScalePerfGroupedDenseRQ8Ties measures a grouped semantic
// search (K=60, depth 120) whose quantized distances tie inside the retained
// groups, as RQ-8 distances commonly do.
func BenchmarkWeaviateScalePerfGroupedDenseRQ8Ties(b *testing.B) {
	interior := []int{0, 2, 10, 30, 57, 61, 80, 117}
	ix := weaviateScalePerfNewIndex(weaviateScalePerfDenseCorpus(weaviateScalePerfTiedLevels(20_000, interior...)))
	store := weaviateScalePerfStore(ix)
	c := weaviateScalePerfCorpus{tenant: true}
	q := retrieval.Request{Query: "harbour", Mode: "semantic", Vector: []float32{1}, GroupBy: "record", K: 60}
	calls := 0
	ix.reset()
	for b.Loop() {
		if _, err := weaviateScalePerfSearch(b.Context(), store, c, q); err != nil {
			b.Fatal(err)
		}
		for _, r := range ix.reset() {
			if r.vector {
				calls++
			}
		}
	}
	b.ReportMetric(float64(calls)/float64(b.N), "dense-rpcs/op")
}
