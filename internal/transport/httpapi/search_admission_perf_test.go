package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

const (
	searchAdmissionPerfKey = "search-admission-perf-observer"
)

var searchAdmissionPerfCursorKey = []byte("cursor-key-0123456789abcdef0123456789")

type searchAdmissionPerfDep struct {
	mu           sync.RWMutex
	delay        time.Duration
	searchErr    error
	maxLatencyMS int
	barrier      chan struct{}
	release      chan struct{}
}

func (d *searchAdmissionPerfDep) setBehavior(delay time.Duration, err error) {
	d.mu.Lock()
	d.delay = delay
	d.searchErr = err
	d.mu.Unlock()
}

func (*searchAdmissionPerfDep) Authorize(context.Context, corpus.Scope, []string) error { return nil }

func (*searchAdmissionPerfDep) Generation(context.Context, string, string) (content.Generation, error) {
	return content.Generation{ID: "gen", ProfileVersion: retrieval.ProfileVersion, SpaceID: "space"}, nil
}

func (*searchAdmissionPerfDep) Publish(context.Context, content.Generation, string, string, string, content.Version, content.Segmentation) error {
	return nil
}

func (*searchAdmissionPerfDep) PublishEmbeddings(context.Context, content.Generation, string, []content.EmbeddingData) error {
	return nil
}

func (d *searchAdmissionPerfDep) Search(ctx context.Context, _ []retrieval.Route, _ corpus.Scope, _ retrieval.Request) ([]content.Candidate, error) {
	d.mu.RLock()
	delay := d.delay
	err := d.searchErr
	barrier := d.barrier
	release := d.release
	d.mu.RUnlock()

	if barrier != nil {
		barrier <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	return []content.Candidate{}, nil
}

func (d *searchAdmissionPerfDep) Manifest() *plugins.Manifest {
	return &plugins.Manifest{
		ID:      "core.retrieve",
		Version: "1.0.0",
		Contributions: plugins.Contributions{Retrieval: &plugins.Retrieval{
			Profiles: map[string]plugins.RetrievalProfile{
				"default": {MaxLatencyMS: d.maxLatencyMS},
			},
		}},
	}
}

func (*searchAdmissionPerfDep) Configuration() json.RawMessage { return json.RawMessage(`{}`) }

func (*searchAdmissionPerfDep) Round(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
	if q.Round == 1 {
		return json.Marshal(map[string]any{
			"requests": []any{
				map[string]any{"primitive": "bm25", "query_text": q.Query.Text, "k": q.Limit},
			},
		})
	}
	return json.Marshal(map[string]any{"ranking": map[string]any{"hits": []any{}}})
}

func searchAdmissionPerfNewHandler(t *testing.T, dep *searchAdmissionPerfDep, limiter *SearchAdmission) (http.Handler, *telemetry.LoadMetrics) {
	t.Helper()
	metrics := telemetry.NewLoadMetrics()
	keys := map[string]corpus.Scope{
		searchAdmissionPerfKey: {
			Organization: "org_a",
			Actions:      []string{"search:query", "content:read"},
			Corpora:      []string{"*"},
		},
	}
	h, err := New(
		nil,
		content.Service{},
		retrieval.Service{Ranker: dep, Routing: dep, Projection: dep},
		uploads.Service{},
		keys,
		searchAdmissionPerfCursorKey,
		WithLoadMetrics(metrics),
		WithSearchAdmission(limiter),
	)
	if err != nil {
		t.Fatal(err)
	}
	return h, metrics
}

func searchAdmissionPerfDoRequest(h http.Handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v0/search", strings.NewReader(`{"query":"harbour","corpus_ids":["corpus_a"],"mode":"lexical"}`))
	req.Header.Set("Authorization", "Bearer "+searchAdmissionPerfKey)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Verifies that SearchAdmission honors result.Usage.Objective on DefaultProfile
// (preventing AIMD collapse from 64 to MinLimit=4 on healthy >300ms default
// searches), still backs off when latency exceeds the profile's objective or on
// overload errors, and falls back to defaultSearchTargetLatency when
// Objective == 0.
func TestSearchAdmissionPerfDefaultProfileHonorsObjective(t *testing.T) {
	t.Run("healthy default profile above 300ms keeps full concurrency", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dep := &searchAdmissionPerfDep{delay: 750 * time.Millisecond, maxLatencyMS: 2000}
			limiter := NewSearchAdmission(SearchAdmissionConfig{}) // default 64 limit, 300ms fallback target
			h, _ := searchAdmissionPerfNewHandler(t, dep, limiter)

			// Run multiple concurrent waves of healthy 750ms default-profile
			// searches (> 300ms default fallback, well within 2000ms objective).
			for wave := 0; wave < 4; wave++ {
				var wg sync.WaitGroup
				var failed atomic.Int32
				for i := 0; i < 32; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						w := searchAdmissionPerfDoRequest(h)
						if w.Code != http.StatusOK {
							failed.Add(1)
						}
					}()
				}
				wg.Wait()
				if failed.Load() != 0 {
					t.Fatalf("wave %d: %d/32 healthy default-profile requests failed; want 0", wave, failed.Load())
				}
				time.Sleep(260 * time.Millisecond)
			}

			stats := limiter.Stats()
			if stats.Limit < defaultSearchInitialLimit || stats.InUse != 0 || stats.Queued != 0 {
				t.Fatalf("healthy 750ms default-profile traffic (objective=2000ms) collapsed admission: %+v; want Limit >= %d", stats, defaultSearchInitialLimit)
			}

			// Exceeding the default profile's 2000ms objective must still back off.
			dep.setBehavior(2400*time.Millisecond, nil)
			for step := 0; step < 3; step++ {
				w := searchAdmissionPerfDoRequest(h)
				if w.Code != http.StatusOK {
					t.Fatalf("slow step %d: status=%d; want 200", step, w.Code)
				}
				time.Sleep(260 * time.Millisecond)
			}
			afterSlow := limiter.Stats()
			if afterSlow.Limit >= stats.Limit {
				t.Fatalf("default-profile latency above 2000ms objective did not back off: before=%d after=%d", stats.Limit, afterSlow.Limit)
			}

			// Overload error (ErrUnavailable) must also continue backing off.
			dep.setBehavior(50*time.Millisecond, retrieval.ErrUnavailable)
			for step := 0; step < 3; step++ {
				w := searchAdmissionPerfDoRequest(h)
				if w.Code != http.StatusServiceUnavailable {
					t.Fatalf("overload step %d: status=%d; want 503", step, w.Code)
				}
				time.Sleep(260 * time.Millisecond)
			}
			afterOverload := limiter.Stats()
			if afterOverload.Limit >= afterSlow.Limit {
				t.Fatalf("overload errors did not continue backing off: before=%d after=%d", afterSlow.Limit, afterOverload.Limit)
			}
		})
	})

	t.Run("zero objective falls back to defaultSearchTargetLatency", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dep := &searchAdmissionPerfDep{delay: 450 * time.Millisecond, maxLatencyMS: 0}
			limiter := NewSearchAdmission(SearchAdmissionConfig{}) // default 300ms target
			h, _ := searchAdmissionPerfNewHandler(t, dep, limiter)

			for step := 0; step < 4; step++ {
				w := searchAdmissionPerfDoRequest(h)
				if w.Code != http.StatusOK {
					t.Fatalf("fallback step %d: status=%d; want 200", step, w.Code)
				}
				time.Sleep(260 * time.Millisecond)
			}
			stats := limiter.Stats()
			if stats.Limit >= defaultSearchInitialLimit {
				t.Fatalf("zero-objective default profile did not fall back to 300ms target: stats=%+v", stats)
			}
		})
	})
}

// Exercises concurrent HTTP default-profile searches under -race without
// wall-clock sleeps, proving zero 503s, zero leaked admission slots, and clean
// concurrent synchronization.
func TestSearchAdmissionPerfDefaultProfileConcurrentRace(t *testing.T) {
	const workers = 32
	dep := &searchAdmissionPerfDep{
		maxLatencyMS: 2000,
		barrier:      make(chan struct{}, workers),
		release:      make(chan struct{}),
	}
	limiter := NewSearchAdmission(SearchAdmissionConfig{})
	h, _ := searchAdmissionPerfNewHandler(t, dep, limiter)

	var (
		wg      sync.WaitGroup
		okCount atomic.Int32
		badCode atomic.Int32
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := searchAdmissionPerfDoRequest(h)
			if w.Code == http.StatusOK {
				okCount.Add(1)
			} else {
				badCode.Store(int32(w.Code))
			}
		}()
	}
	for i := 0; i < workers; i++ {
		<-dep.barrier
	}
	if stats := limiter.Stats(); stats.InUse != workers || stats.Queued != 0 {
		close(dep.release)
		wg.Wait()
		t.Fatalf("in-flight stats=%+v; want InUse=%d Queued=0", stats, workers)
	}
	close(dep.release)
	wg.Wait()

	if okCount.Load() != workers {
		t.Fatalf("concurrent default searches: ok=%d/%d bad_status=%d", okCount.Load(), workers, badCode.Load())
	}
	if stats := limiter.Stats(); stats.InUse != 0 || stats.Queued != 0 || stats.Limit < defaultSearchInitialLimit {
		t.Fatalf("post-drain stats=%+v; want InUse=0 Queued=0 Limit>=%d", stats, defaultSearchInitialLimit)
	}
}

// searchAdmissionPerfLegacyHitsToTransport preserves the original map[string]any
// CommonMetadata unmarshal/remarshal and per-hit pointer allocations for parity
// verification and paired before/after benchmarks.
func searchAdmissionPerfLegacyHitsToTransport(hits []retrieval.Hit) []transport.SearchHit {
	items := make([]transport.SearchHit, len(hits))
	for i, h := range hits {
		hit := transport.SearchHit{
			EmbeddingArtifactId:    optionalString(h.EmbeddingID),
			VectorSpaceId:          optionalString(h.SpaceID),
			RecordId:               h.RecordID,
			VersionId:              h.VersionID,
			PartKey:                h.Segment.PartKey,
			SegmentId:              h.Segment.ID,
			SegmentationId:         h.SegmentationID,
			ProjectionGenerationId: h.GenerationID,
			Rank:                   i + 1,
			Excerpt: transport.SearchExcerpt{
				Text:             h.Segment.AnchorText(),
				Start:            h.Segment.Start,
				End:              h.Segment.End,
				CoordinateSystem: "unicode_codepoint",
			},
			Availability: availabilityToTransport(h.Availability),
			Explanation:  optionalString(h.Explanation),
		}
		if h.CorpusID != "" {
			source := sourceToTransport(content.Source{CorpusID: h.CorpusID, Namespace: h.Namespace, RecordKey: h.RecordKey})
			hit.Source = &source
		}
		if !h.AcceptedAt.IsZero() {
			acceptedAt := h.AcceptedAt.UTC()
			hit.AcceptedAt = &acceptedAt
		}
		hit.Title = optionalString(h.Title)
		if len(h.CommonMetadata) > 0 {
			var metadata map[string]any
			decoder := json.NewDecoder(bytes.NewReader(h.CommonMetadata))
			decoder.UseNumber()
			if err := decoder.Decode(&metadata); err == nil && len(metadata) > 0 &&
				len(bytes.TrimSpace(h.CommonMetadata[decoder.InputOffset():])) == 0 {
				hit.CommonMetadata = &metadata
			}
		}
		if h.Segment.Derivation.Region != nil {
			r := h.Segment.Derivation.Region
			region := transport.ImageRegion{
				CoordinateSystem: transport.ImageRegionCoordinateSystem(r.CoordinateSystem),
				X:                float32(r.X),
				Y:                float32(r.Y),
				Width:            float32(r.Width),
				Height:           float32(r.Height),
				Label:            optionalString(r.Label),
			}
			if r.ImageWidth > 0 {
				w := r.ImageWidth
				region.ImageWidth = &w
			}
			if r.ImageHeight > 0 {
				ht := r.ImageHeight
				region.ImageHeight = &ht
			}
			hit.Region = &region
		}
		modality := transport.Modality(h.Segment.Derivation.InferredModality())
		hit.Modality = &modality
		if temporal := h.Segment.Derivation.Temporal; temporal.Valid() {
			hit.Temporal = &transport.SearchHitTemporal{
				Unit:    transport.SearchHitTemporalUnit(temporal.Unit),
				StartMs: temporal.StartMS,
				EndMs:   temporal.EndMS,
			}
		}
		if m := h.Media; m != nil {
			hit.Media = mediaToTransport(h.RecordID, h.VersionID, *m)
		}
		if len(h.Segment.SourceExcerpts) > 0 {
			hit.PassageText = optionalString(h.Segment.Text)
			type excerpt = struct {
				CoordinateSystem transport.SearchHitSourceExcerptsCoordinateSystem `json:"coordinate_system"`
				End              int                                               `json:"end"`
				PartKey          string                                            `json:"part_key"`
				Start            int                                               `json:"start"`
				Text             string                                            `json:"text"`
			}
			excerpts := make([]excerpt, len(h.Segment.SourceExcerpts))
			for j, source := range h.Segment.SourceExcerpts {
				excerpts[j] = excerpt{"unicode_codepoint", source.End, source.PartKey, source.Start, source.Text}
			}
			hit.SourceExcerpts = &excerpts
		}
		items[i] = hit
	}
	return items
}

// searchAdmissionPerfPriorCommonMetadata preserves the multi-pass json.Valid +
// utf8.Valid + bytes.Contains implementation for paired before/after benchmarks.
func searchAdmissionPerfPriorCommonMetadata(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) <= 2 || !json.Valid(raw) || len(bytes.TrimSpace(raw[1:len(raw)-1])) == 0 {
		return nil
	}
	if utf8.Valid(raw) && !bytes.Contains(raw, []byte(`\ud`)) && !bytes.Contains(raw, []byte(`\uD`)) {
		return raw
	}
	var metadata map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&metadata); err != nil {
		return nil
	}
	normalized, err := json.Marshal(metadata)
	if err != nil {
		return nil
	}
	return normalized
}

func searchAdmissionPerfDecodeJSON(t *testing.T, data []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode JSON %s: %v", data, err)
	}
	return out
}

// Guarantees exact JSON semantic and omitempty parity between the direct
// single-pass searchResponseHit / searchCommonMetadata path and the legacy
// map[string]any implementation across valid, empty, malformed, Unicode, and
// surrogate edge cases.
func TestSearchAdmissionPerfCommonMetadataParity(t *testing.T) {
	accepted := time.Date(2026, 10, 2, 3, 4, 5, 0, time.UTC)
	duration := int64(4200)
	cases := []struct {
		name string
		raw  string
	}{
		{name: "nil"},
		{name: "whitespace only", raw: "  \t\r\n "},
		{name: "empty object", raw: "{}"},
		{name: "empty object with whitespace", raw: "{ \n\t\r }"},
		{name: "null", raw: "null"},
		{name: "array", raw: "[1,2]"},
		{name: "bool true", raw: "true"},
		{name: "bool false", raw: "false"},
		{name: "number", raw: "42"},
		{name: "string", raw: `"hello"`},
		{name: "malformed value", raw: `{"x":}`},
		{name: "malformed unclosed", raw: `{"x":1`},
		{name: "malformed leading zero", raw: `{"x":01}`},
		{name: "malformed trailing dot", raw: `{"x":1.}`},
		{name: "malformed empty exponent", raw: `{"x":1e}`},
		{name: "malformed plus sign", raw: `{"x":+1}`},
		{name: "malformed bad escape", raw: `{"x":"\q"}`},
		{name: "malformed bad unicode hex", raw: `{"x":"\u123g"}`},
		{name: "malformed control char", raw: "{\"x\":\"\x01\"}"},
		{name: "malformed trailing bool digit", raw: `{"x":true1}`},
		{name: "malformed trailing comma", raw: `{"x":1,}`},
		{name: "trailing token null", raw: `{"x":1} null`},
		{name: "trailing token object", raw: `{"x":1} {}`},
		{name: "leading non-JSON space", raw: "\u00a0" + `{"x":1}`},
		{name: "trailing unicode space and int64", raw: "\t" + `{"score":9223372036854775807,"neg":-9223372036854775808}` + "\u00a0"},
		{name: "nested html and primitives", raw: `{"a":[{"b":"<script>&</script>"},null,true,false,-1.5e+2],"empty":{},"arr":[]}`},
		{name: "valid multibyte utf8", raw: "{\"city\":\"Zürich\",\"note\":\"café — 🌊\",\"replacement\":\"\xef\xbf\xbd\"}"},
		{name: "escaped backslash before ud800", raw: `{"raw":"\\ud800"}`},
		{name: "invalid utf8 byte", raw: "{\"x\":\"\xff\"}"},
		{name: "unpaired high surrogate", raw: `{"x":"\ud800"}`},
		{name: "unpaired low surrogate upper", raw: `{"x":"\uDFFF"}`},
		{name: "valid surrogate pair", raw: `{"x":"\ud83d\ude00"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hit := retrieval.Hit{
				Hydrated: content.Hydrated{
					RecordID:       "rec-1",
					VersionID:      "ver-1",
					SegmentationID: "segm-1",
					GenerationID:   "gen-1",
					CorpusID:       "corpus_a",
					Namespace:      "survey",
					RecordKey:      "key-1",
					AcceptedAt:     accepted,
					Title:          "Harbour survey",
					CommonMetadata: json.RawMessage(tc.raw),
					EmbeddingID:    "emb-1",
					SpaceID:        "space-1",
					Availability:   content.Availability{State: "retrieval_ready", Current: true, Searchable: true},
					Media:          &content.HitMedia{PartKey: "audio", MediaType: "audio/mpeg", BlobID: "blob-1", Modality: content.ModalityAudio, DurationMS: &duration},
					Segment: content.Segment{
						ID:      "seg-1",
						PartKey: "body",
						Text:    "Stream level observation",
						End:     24,
						Derivation: content.SegmentDerivation{
							Modality: content.ModalityText,
							Region:   &content.ImageRegion{CoordinateSystem: "normalized_bbox", X: 0.1, Y: 0.2, Width: 0.5, Height: 0.5, Label: "gauge", ImageWidth: 640, ImageHeight: 480},
							Temporal: &content.TemporalAnchor{Unit: "milliseconds", StartMS: 100, EndMS: 500},
						},
						SourceExcerpts: []content.SourceExcerpt{{SourceRange: content.SourceRange{PartKey: "body", Start: 0, End: 24}, Text: "Stream level observation"}},
					},
				},
				Explanation: "bm25 match",
			}
			hits := []retrieval.Hit{hit, {Hydrated: content.Hydrated{RecordID: "rec-minimal", VersionID: "ver-minimal", CommonMetadata: json.RawMessage(tc.raw)}}}

			legacyBytes, err := json.Marshal(transport.SearchResponse{Items: searchAdmissionPerfLegacyHitsToTransport(hits)})
			if err != nil {
				t.Fatalf("marshal legacy: %v", err)
			}
			gotBytes, err := json.Marshal(searchResponse{Items: searchHitsToTransport(hits)})
			if err != nil {
				t.Fatalf("marshal optimized: %v", err)
			}

			legacyVal := searchAdmissionPerfDecodeJSON(t, legacyBytes)
			gotVal := searchAdmissionPerfDecodeJSON(t, gotBytes)
			if !reflect.DeepEqual(gotVal, legacyVal) {
				t.Fatalf("JSON mismatch for %q:\ngot:  %s\nwant: %s", tc.raw, gotBytes, legacyBytes)
			}
		})
	}
}

// Prevents silent drift between searchResponseHit and generated
// transport.SearchHit by asserting identical JSON tags and field order.
func TestSearchAdmissionPerfHitSchemaMatchesGenerated(t *testing.T) {
	genType := reflect.TypeOf(transport.SearchHit{})
	optType := reflect.TypeOf(searchResponseHit{})
	if genType.NumField() != optType.NumField() {
		t.Fatalf("searchResponseHit has %d fields; transport.SearchHit has %d", optType.NumField(), genType.NumField())
	}
	for i := 0; i < genType.NumField(); i++ {
		gf, of := genType.Field(i), optType.Field(i)
		if gf.Name != of.Name || gf.Tag.Get("json") != of.Tag.Get("json") {
			t.Fatalf("field %d mismatch: got (%s, json:%q); want (%s, json:%q)",
				i, of.Name, of.Tag.Get("json"), gf.Name, gf.Tag.Get("json"))
		}
	}
}

func searchAdmissionPerfFixtureHits(k int) []retrieval.Hit {
	accepted := time.Date(2026, 10, 2, 3, 4, 5, 0, time.UTC)
	hits := make([]retrieval.Hit, k)
	for i := range hits {
		passage := fmt.Sprintf("%03d — %s", i, strings.Repeat("Stream level, east bank and coastal survey. ", 25))
		source := content.SourceRange{PartKey: "body", End: len([]rune(passage))}
		hits[i].Hydrated = content.Hydrated{
			RecordID:       fmt.Sprintf("record-%03d", i),
			VersionID:      fmt.Sprintf("version-%03d", i),
			SegmentationID: "segmentation",
			GenerationID:   "generation",
			CorpusID:       "corpus_a",
			Namespace:      "survey",
			RecordKey:      fmt.Sprint(i),
			AcceptedAt:     accepted,
			Title:          "Water level survey",
			CommonMetadata: json.RawMessage(`{"score":9223372036854775807,"tags":["flooding","river","coastal"],"published":true,"region":"north","language":"en"}`),
			EmbeddingID:    fmt.Sprintf("embedding-%03d", i),
			SpaceID:        "text@1",
			Availability:   content.Availability{State: "retrieval_ready", Current: true, Searchable: true},
			Segment: content.Segment{
				ID:             fmt.Sprintf("segment-%03d", i),
				PartKey:        "body",
				Text:           passage,
				End:            source.End,
				SourceExcerpts: []content.SourceExcerpt{{SourceRange: source, Text: passage}},
			},
		}
	}
	return hits
}

func BenchmarkSearchAdmissionPerfCommonMetadata(b *testing.B) {
	payload := json.RawMessage(`{"score":9223372036854775807,"tags":["flooding","river","coastal"],"published":true,"region":"north","language":"en","city":"Zürich"}`)

	b.Run("legacy_map_unmarshal_marshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var metadata map[string]any
			decoder := json.NewDecoder(bytes.NewReader(payload))
			decoder.UseNumber()
			if err := decoder.Decode(&metadata); err != nil || len(metadata) == 0 ||
				len(bytes.TrimSpace(payload[decoder.InputOffset():])) != 0 {
				b.Fatal("unexpected legacy decode failure")
			}
			if _, err := json.Marshal(metadata); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("prior_multipass_json_valid", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if out := searchAdmissionPerfPriorCommonMetadata(payload); len(out) == 0 {
				b.Fatal("unexpected empty metadata")
			}
		}
	})

	b.Run("optimized_single_pass", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if out := searchCommonMetadata(payload); len(out) == 0 {
				b.Fatal("unexpected empty metadata")
			}
		}
	})
}

func BenchmarkSearchAdmissionPerfHitsToTransport(b *testing.B) {
	for _, k := range []int{50, 100} {
		hits := searchAdmissionPerfFixtureHits(k)
		b.Run(fmt.Sprintf("K%d/legacy_map_and_pointers", k), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				resp := transport.SearchResponse{Items: searchAdmissionPerfLegacyHitsToTransport(hits)}
				if err := json.NewEncoder(io.Discard).Encode(resp); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("K%d/optimized_direct_raw_and_slabs", k), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				resp := searchResponse{Items: searchHitsToTransport(hits)}
				if err := json.NewEncoder(io.Discard).Encode(resp); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
