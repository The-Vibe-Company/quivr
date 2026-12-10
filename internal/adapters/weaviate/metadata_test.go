package weaviate

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

type metadataAttachFixture struct {
	t        *testing.T
	ctx      context.Context
	store    *Store
	gen      content.Generation
	org      string
	corpusID string
}

func newMetadataAttachFixture(t *testing.T) *metadataAttachFixture {
	t.Helper()
	path := os.Getenv("QUIVR_ADAPTER_CONFIG")
	if path == "" {
		t.Skip("make verify real adapters")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		WeaviateURL         string `json:"weaviate_url"`
		WeaviateGRPCAddress string `json:"weaviate_grpc_address"`
		WeaviateAPIKey      string `json:"weaviate_api_key"`
	}
	if err = json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	store, closeStore, err := NewWithTransport(cfg.WeaviateURL, cfg.WeaviateGRPCAddress, outbound.TLS{}, cfg.WeaviateAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStore)
	f := &metadataAttachFixture{t: t, ctx: ctx, store: store, org: "adapter-attach", corpusID: "corpus-attach"}
	collection := "QuivrAttach" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if err = f.store.Bootstrap(ctx, collection); err != nil {
		t.Fatal(err)
	}
	f.gen = content.Generation{ID: "generation-attach", Collection: collection, ProfileVersion: retrieval.ProfileVersion, SpaceID: "space-attach"}
	return f
}

func (f *metadataAttachFixture) segmentation(id, text string) content.Segmentation {
	return content.Segmentation{ID: "seg-" + id, VersionID: "version-" + id, Segments: []content.Segment{{ID: id, PartKey: "body", Text: text}}}
}

func (f *metadataAttachFixture) embedding(g content.Generation, segmentID string, vector []float32) content.EmbeddingData {
	raw, err := content.VectorBytes(vector)
	if err != nil {
		f.t.Fatal(err)
	}
	return content.EmbeddingData{Artifact: content.Embedding{Organization: f.org, SpaceID: g.SpaceID, SegmentID: segmentID, Payload: content.Blob{SHA256: content.Hash(raw)}}, Vector: vector}
}

func metadataUnitVector(seed int) []float32 {
	v := make([]float32, 384)
	n := 0.0
	for i := range v {
		v[i] = float32(math.Sin(float64(seed*7+i) + 0.5))
		n += float64(v[i]) * float64(v[i])
	}
	for i := range v {
		v[i] = float32(float64(v[i]) / math.Sqrt(n))
	}
	return v
}

// Owns engine filtering before ranking: more nonmatching anchors than the
// candidate window cannot hide a matching low-ranked document. Enriched
// anchors must retain all typed fields, and quoted/multiword values stay exact.
func TestMetadataFilterBeforeRankingInEveryMode(t *testing.T) {
	f := newMetadataAttachFixture(t)
	g := f.gen
	g.MetadataProjected = true
	g.Fields = []corpus.Field{{Name: "urgency", SourcePointer: "/provenance/urgency", Type: "number", Roles: []string{"filter"}}, {Name: "labels", SourcePointer: "/provenance/labels", Type: "string_array", Roles: []string{"filter"}}, {Name: "urgent", SourcePointer: "/provenance/urgent", Type: "boolean", Roles: []string{"filter"}}}
	empty, err := f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org, Corpora: []string{"*"}}, retrieval.Request{Query: "harbour", Mode: "lexical", Metadata: []corpus.MetadataFilter{{Field: "metadata.language", AnyOf: []any{"en"}}, {Field: "labels", AnyOf: []any{"label-59"}}}})
	if err != nil || len(empty) != 0 {
		t.Fatalf("filtered empty generation = %v %v", empty, err)
	}
	publish := func(id, language, text string) {
		seg := f.segmentation(id, text)
		labels := make([]any, 60)
		for i := range labels {
			labels[i] = fmt.Sprintf("label-%d", i)
		}
		labels[0] = ""
		labels[1] = strings.Repeat("x", 201)
		v := content.Version{ID: seg.VersionID, Provenance: map[string]any{"urgency": 2.0, "urgent": true, "labels": labels}, Extensions: content.Extensions{"quivr.metadata": {SchemaVersion: "1", Data: map[string]any{"language": language, "tags": []any{"sea \"weather\"", "science"}, "published_at": "2026-10-01T12:30:00Z"}}}}
		if err := f.store.Publish(f.ctx, g, f.org, f.corpusID, "source", v, seg); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i <= retrieval.CandidateLimit; i++ {
		publish(fmt.Sprintf("loud-%03d", i), "fr", "harbour harbour harbour")
	}
	publish("quiet", "en", "a harbour report")
	query := metadataUnitVector(1)
	if err := f.store.PublishEmbeddings(f.ctx, g, f.org, []content.EmbeddingData{f.embedding(g, "loud-000", query), f.embedding(g, "quiet", metadataUnitVector(2))}); err != nil {
		t.Fatal(err)
	}
	routes := []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}
	scope := corpus.Scope{Organization: f.org, Corpora: []string{"*"}}
	unfiltered, err := f.store.Search(f.ctx, routes, scope, retrieval.Request{Query: "harbour", Mode: "lexical"})
	if err != nil {
		t.Fatal(err)
	}
	if len(unfiltered) != retrieval.CandidateLimit {
		t.Fatalf("unfiltered candidate window = %d", len(unfiltered))
	}
	for _, hit := range unfiltered {
		if hit.SegmentID == "quiet" {
			t.Fatal("quiet already in unfiltered window")
		}
	}
	filters := []corpus.MetadataFilter{{Field: "metadata.language", AnyOf: []any{"en"}}, {Field: "metadata.tags", AnyOf: []any{"absent", "sea \"weather\""}}, {Field: "metadata.published_at", Gte: "2026-10-01T12:30:00Z", Lte: "2026-10-01T12:30:00Z"}, {Field: "urgency", AnyOf: []any{2.0}}, {Field: "urgent", AnyOf: []any{true}}, {Field: "labels", AnyOf: []any{"label-59"}}}
	for _, mode := range []string{"lexical", "semantic", "hybrid"} {
		candidates, err := f.store.Search(f.ctx, routes, scope, retrieval.Request{Query: "harbour", Vector: query, Mode: mode, Metadata: filters})
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		seen := map[string]bool{}
		for _, c := range candidates {
			seen[c.SegmentID] = true
		}
		if len(seen) != 1 || !seen["quiet"] {
			t.Fatalf("%s matched %v, want quiet only", mode, seen)
		}
	}
	// Equality is byte-exact rather than a token or whitespace comparison.
	filters[1].AnyOf = []any{" sea \"weather\""}
	got, err := f.store.Search(f.ctx, routes, scope, retrieval.Request{Query: "harbour", Mode: "lexical", Metadata: filters})
	if err != nil || len(got) != 0 {
		t.Fatalf("exact tag negative control = %v, %v", got, err)
	}
}

func resetMetadataPropertyCache() {
	metadataPropertyCacheMu.Lock()
	clear(metadataPropertyCache)
	metadataPropertyCacheMu.Unlock()
}

func metadataPropertyCacheLen() int {
	metadataPropertyCacheMu.RLock()
	n := len(metadataPropertyCache)
	metadataPropertyCacheMu.RUnlock()
	return n
}

func TestMetadataPropertyCache(t *testing.T) {
	resetMetadataPropertyCache()
	t.Cleanup(resetMetadataPropertyCache)

	legacyGen := content.Generation{ItemKeywordsProjected: false}
	rangeGen := content.Generation{ItemKeywordsProjected: true}

	fields := []corpus.Field{
		{Name: "metadata.language", Type: "string"},
		{Name: "metadata.tags", Type: "string_array"},
		{Name: "metadata.published_at", Type: "datetime"},
		{Name: "urgency", Type: "number"},
		{Name: "urgent", Type: "boolean"},
		{Name: "", Type: "string"},
	}

	for _, f := range fields {
		got := metadataProperty(f)
		want := computeMetadataProperty(f.Name, f.Type, false)
		if got != want {
			t.Fatalf("metadataProperty(%+v) = %q, want %q", f, got, want)
		}
		if got2 := metadataPropertyFor(legacyGen, f); got2 != want {
			t.Fatalf("metadataPropertyFor(legacy, %+v) = %q, want %q", f, got2, want)
		}
		wantRange := computeMetadataProperty(f.Name, f.Type, f.Type == "datetime")
		gotRange := metadataPropertyFor(rangeGen, f)
		if gotRange != wantRange {
			t.Fatalf("metadataPropertyFor(range, %+v) = %q, want %q", f, gotRange, wantRange)
		}
		if f.Type == "datetime" && gotRange == got {
			t.Fatalf("datetime range_v1 property %q collided with legacy %q", gotRange, got)
		}
		if f.Type != "datetime" && gotRange != got {
			t.Fatalf("non-datetime property %q differed from legacy %q", gotRange, got)
		}
	}

	// Cache hits must not allocate.
	dateField := corpus.Field{Name: "metadata.published_at", Type: "datetime"}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = metadataProperty(dateField)
		_ = metadataPropertyFor(rangeGen, dateField)
	}); allocs != 0 {
		t.Fatalf("cached metadataProperty allocated %v times per run, want 0", allocs)
	}

	// Verify bounded cap at maxMetadataPropertyCache (cleared on overflow).
	resetMetadataPropertyCache()
	for i := range maxMetadataPropertyCache {
		f := corpus.Field{Name: fmt.Sprintf("field_%d", i), Type: "string"}
		got := metadataProperty(f)
		if want := computeMetadataProperty(f.Name, f.Type, false); got != want {
			t.Fatalf("entry %d = %q, want %q", i, got, want)
		}
	}
	if n := metadataPropertyCacheLen(); n != maxMetadataPropertyCache {
		t.Fatalf("cache len after filling = %d, want %d", n, maxMetadataPropertyCache)
	}
	// Existing key lookup at capacity must not clear the cache.
	_ = metadataProperty(corpus.Field{Name: "field_0", Type: "string"})
	if n := metadataPropertyCacheLen(); n != maxMetadataPropertyCache {
		t.Fatalf("cache len after hit at capacity = %d, want %d", n, maxMetadataPropertyCache)
	}
	// Overflow clears and inserts only the new entry.
	overflowField := corpus.Field{Name: "field_overflow", Type: "datetime"}
	gotOverflow := metadataPropertyFor(rangeGen, overflowField)
	if want := computeMetadataProperty(overflowField.Name, overflowField.Type, true); gotOverflow != want {
		t.Fatalf("overflow entry = %q, want %q", gotOverflow, want)
	}
	if n := metadataPropertyCacheLen(); n != 1 {
		t.Fatalf("cache len after overflow = %d, want 1", n)
	}
	// Evicted key still computes the exact same property and repopulates.
	if got := metadataProperty(corpus.Field{Name: "field_0", Type: "string"}); got != computeMetadataProperty("field_0", "string", false) {
		t.Fatalf("recomputed evicted key mismatch: %q", got)
	}
	if n := metadataPropertyCacheLen(); n != 2 {
		t.Fatalf("cache len after repopulating evicted key = %d, want 2", n)
	}
}

func TestMetadataPropertyCacheConcurrent(t *testing.T) {
	resetMetadataPropertyCache()
	t.Cleanup(resetMetadataPropertyCache)

	const workers = 16
	const keysPerWorker = 300 // 4800 total > maxMetadataPropertyCache (2048) to force concurrent overflows.

	legacyGen := content.Generation{ItemKeywordsProjected: false}
	rangeGen := content.Generation{ItemKeywordsProjected: true}

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range keysPerWorker {
				hot := corpus.Field{Name: fmt.Sprintf("hot_%d", i%16), Type: "datetime"}
				if got, want := metadataProperty(hot), computeMetadataProperty(hot.Name, hot.Type, false); got != want {
					errCh <- fmt.Errorf("worker %d hot legacy: got %q want %q", worker, got, want)
					return
				}
				if got, want := metadataPropertyFor(rangeGen, hot), computeMetadataProperty(hot.Name, hot.Type, true); got != want {
					errCh <- fmt.Errorf("worker %d hot range: got %q want %q", worker, got, want)
					return
				}

				unique := corpus.Field{Name: fmt.Sprintf("w%d_k%d", worker, i), Type: "string"}
				if got, want := metadataPropertyFor(legacyGen, unique), computeMetadataProperty(unique.Name, unique.Type, false); got != want {
					errCh <- fmt.Errorf("worker %d unique: got %q want %q", worker, got, want)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if n := metadataPropertyCacheLen(); n > maxMetadataPropertyCache {
		t.Fatalf("cache len = %d, exceeds max %d", n, maxMetadataPropertyCache)
	}
}

func TestSameMetadataMatchesJSON(t *testing.T) {
	type customStruct struct {
		K int `json:"k"`
	}
	type namedString string
	var nilIntPtr *int
	one := 1

	values := []struct {
		name string
		val  any
	}{
		{"nil", nil},
		{"str_empty", ""},
		{"str_hello", "hello"},
		{"str_zero", "0"},
		{"str_true", "true"},
		{"str_null", "null"},
		{"str_arr", "[]"},
		{"str_date", "2026-10-01T12:30:00Z"},
		{"str_quote", `sea "weather"`},
		{"str_unicode", "café"},
		{"bool_false", false},
		{"bool_true", true},
		{"int_0", int(0)},
		{"int_1", int(1)},
		{"int_neg1", int(-1)},
		{"int_42", int(42)},
		{"int8_min", int8(-128)},
		{"int16_1000", int16(1000)},
		{"int32_1<<24", int32(1 << 24)},
		{"int64_0", int64(0)},
		{"int64_1<<53", int64(1 << 53)},
		{"int64_1<<53+1", int64((1 << 53) + 1)},
		{"int64_1<<62", int64(1 << 62)},
		{"int64_round_edge", int64(9223372036854775000)},
		{"int64_max", int64(math.MaxInt64)},
		{"int64_min", int64(math.MinInt64)},
		{"uint_0", uint(0)},
		{"uint_42", uint(42)},
		{"uint8_255", uint8(255)},
		{"uint16_1000", uint16(1000)},
		{"uint32_1<<24", uint32(1 << 24)},
		{"uint64_0", uint64(0)},
		{"uint64_1<<53", uint64(1 << 53)},
		{"uint64_maxint64", uint64(math.MaxInt64)},
		{"uint64_max", uint64(math.MaxUint64)},
		{"uintptr_42", uintptr(42)},
		{"f64_0", float64(0)},
		{"f64_neg0", math.Copysign(0, -1)},
		{"f64_1", float64(1)},
		{"f64_neg1", float64(-1)},
		{"f64_42", float64(42)},
		{"f64_0.1", float64(0.1)},
		{"f64_1.5", float64(1.5)},
		{"f64_1e-7", float64(1e-7)},
		{"f64_1e-6", float64(1e-6)},
		{"f64_1e20", float64(1e20)},
		{"f64_1e21", float64(1e21)},
		{"f64_1<<53", float64(1 << 53)},
		{"f64_1<<62", float64(1 << 62)},
		{"f64_round_edge", float64(9223372036854774784)},
		{"f64_maxuint64", float64(math.MaxUint64)},
		{"f64_nan", math.NaN()},
		{"f64_inf", math.Inf(1)},
		{"f64_neginf", math.Inf(-1)},
		{"f32_0", float32(0)},
		{"f32_neg0", float32(math.Copysign(0, -1))},
		{"f32_1", float32(1)},
		{"f32_42", float32(42)},
		{"f32_0.1", float32(0.1)},
		{"f32_1.5", float32(1.5)},
		{"f32_1e-7", float32(1e-7)},
		{"f32_1e-6", float32(1e-6)},
		{"f32_1e21", float32(1e21)},
		{"f32_1<<24", float32(1 << 24)},
		{"f32_1<<25", float32(1 << 25)},
		{"f32_nan", float32(math.NaN())},
		{"f32_inf", float32(math.Inf(1))},
		{"s_nil", []string(nil)},
		{"s_empty", []string{}},
		{"s_a", []string{"a"}},
		{"s_ab", []string{"a", "b"}},
		{"s_ba", []string{"b", "a"}},
		{"s_empty_elem", []string{""}},
		{"a_nil", []any(nil)},
		{"a_empty", []any{}},
		{"a_a", []any{"a"}},
		{"a_ab", []any{"a", "b"}},
		{"a_mixed_f64", []any{1.0, "b", true, nil}},
		{"a_mixed_int", []any{int(1), "b", true, []string(nil)}},
		{"a_nested_s", []any{[]string{"x"}}},
		{"a_nested_a", []any{[]any{"x"}}},
		{"a_nested_nil_s", []any{[]string(nil)}},
		{"a_nested_empty_s", []any{[]string{}}},
		{"a_int1", []any{1}},
		{"map_nil", map[string]any(nil)},
		{"map_empty", map[string]any{}},
		{"map_k1f", map[string]any{"k": 1.0}},
		{"map_k1i", map[string]any{"k": 1}},
		{"struct_k1", customStruct{K: 1}},
		{"int_slice_nil", []int(nil)},
		{"int_slice_empty", []int{}},
		{"int_slice_1", []int{1}},
		{"ptr_nil", nilIntPtr},
		{"ptr_one", &one},
		{"json_num_42", json.Number("42")},
		{"named_str", namedString("hello")},
		{"time_utc", time.Date(2026, 10, 1, 12, 30, 0, 0, time.UTC)},
	}

	for _, a := range values {
		for _, b := range values {
			got := sameMetadata(a.val, b.val)
			want := sameMetadataJSON(a.val, b.val)
			if got != want {
				aj, _ := json.Marshal(a.val)
				bj, _ := json.Marshal(b.val)
				t.Errorf("sameMetadata(%s=%#v, %s=%#v) = %v, want %v (json: %q vs %q)", a.name, a.val, b.name, b.val, got, want, string(aj), string(bj))
			}
		}
	}
}

func TestSameMetadataAllocs(t *testing.T) {
	strSlice := []string{"alpha", "beta", "gamma"}
	anySlice := []any{"alpha", "beta", "gamma"}
	strSliceCopy := []string{"alpha", "beta", "gamma"}
	anySliceCopy := []any{"alpha", "beta", "gamma"}

	cases := []struct {
		name string
		a, b any
		want bool
	}{
		{"string_equal", "abc123", "abc123", true},
		{"string_diff", "abc123", "xyz789", false},
		{"bool_equal", true, true, true},
		{"float64_equal", 42.5, 42.5, true},
		{"float64_int_equal", 42.0, int(42), true},
		{"int64_uint64_equal", int64(42), uint64(42), true},
		{"float32_float64_equal", float32(0.1), float64(0.1), true},
		{"float64_large_int", float64(1 << 62), int64(1 << 62), false},
		{"string_slices", strSlice, strSliceCopy, true},
		{"string_and_any_slice", anySlice, strSlice, true},
		{"any_slices", anySlice, anySliceCopy, true},
		{"nil_and_nil_slice", nil, []string(nil), true},
		{"nil_slice_vs_empty", []string(nil), []string{}, false},
		{"type_mismatch", "42", 42.0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameMetadata(tc.a, tc.b); got != tc.want {
				t.Fatalf("sameMetadata = %v, want %v", got, tc.want)
			}
			if allocs := testing.AllocsPerRun(100, func() {
				_ = sameMetadata(tc.a, tc.b)
			}); allocs != 0 {
				t.Fatalf("sameMetadata(%s) allocated %v times per run, want 0", tc.name, allocs)
			}
		})
	}
}

func TestSameMetadataConcurrent(t *testing.T) {
	strSlice := []string{"text", "image", "audio"}
	anySlice := []any{"text", "image", "audio"}
	nestedA := []any{1.0, "x", true, []any{"a", "b"}}
	nestedB := []any{int64(1), "x", true, []string{"a", "b"}}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				if !sameMetadata(anySlice, strSlice) {
					errCh <- fmt.Errorf("anySlice != strSlice")
					return
				}
				if !sameMetadata(nestedA, nestedB) {
					errCh <- fmt.Errorf("nestedA != nestedB")
					return
				}
				if sameMetadata([]string(nil), []string{}) {
					errCh <- fmt.Errorf("nil slice equaled empty slice")
					return
				}
				if !sameMetadata(2.0, int(2)) {
					errCh <- fmt.Errorf("2.0 != 2")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func BenchmarkMetadataProperty(b *testing.B) {
	strField := corpus.Field{Name: "metadata.language", Type: "string"}
	dateField := corpus.Field{Name: "metadata.published_at", Type: "datetime"}
	rangeGen := content.Generation{ItemKeywordsProjected: true}

	b.Run("uncached/legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if got := computeMetadataProperty(strField.Name, strField.Type, false); got == "" {
				b.Fatal("empty property")
			}
		}
	})
	b.Run("cached/legacy", func(b *testing.B) {
		_ = metadataProperty(strField)
		b.ReportAllocs()
		for b.Loop() {
			if got := metadataProperty(strField); got == "" {
				b.Fatal("empty property")
			}
		}
	})
	b.Run("uncached/range_v1", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if got := computeMetadataProperty(dateField.Name, dateField.Type, true); got == "" {
				b.Fatal("empty property")
			}
		}
	})
	b.Run("cached/range_v1", func(b *testing.B) {
		_ = metadataPropertyFor(rangeGen, dateField)
		b.ReportAllocs()
		for b.Loop() {
			if got := metadataPropertyFor(rangeGen, dateField); got == "" {
				b.Fatal("empty property")
			}
		}
	})
	b.Run("cached/parallel", func(b *testing.B) {
		_ = metadataPropertyFor(rangeGen, dateField)
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if got := metadataPropertyFor(rangeGen, dateField); got == "" {
					b.Error("empty property")
				}
			}
		})
	})
}

func BenchmarkSameMetadata(b *testing.B) {
	hashStr := content.Hash([]byte("en"))
	hashStrCopy := strings.Clone(hashStr)
	otherHashStr := content.Hash([]byte("fr"))

	labelsAny := make([]any, 60)
	labelsStr := make([]string, 60)
	for i := range labelsStr {
		h := content.Hash([]byte(fmt.Sprintf("label-%d", i)))
		labelsStr[i] = h
		labelsAny[i] = strings.Clone(h)
	}

	cases := []struct {
		name string
		a, b any
		want bool
	}{
		{"string-equal", hashStr, hashStrCopy, true},
		{"string-mismatch", hashStr, otherHashStr, false},
		{"bool-equal", true, true, true},
		{"float64-int-equal", 2.0, int(2), true},
		{"slice-60-any-vs-str", labelsAny, labelsStr, true},
		{"nil-vs-nil-slice", nil, []string(nil), true},
		{"empty-vs-nil-slice", []string{}, []string(nil), false},
	}

	for _, impl := range []struct {
		name string
		fn   func(a, b any) bool
	}{
		{"json", sameMetadataJSON},
		{"structural", sameMetadata},
	} {
		for _, tc := range cases {
			b.Run(impl.name+"/"+tc.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if got := impl.fn(tc.a, tc.b); got != tc.want {
						b.Fatalf("got %v, want %v", got, tc.want)
					}
				}
			})
		}
	}
}
