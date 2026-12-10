package httpapi

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

func TestSearchWireMatchesEncodingJSON(t *testing.T) {
	duration := int64(4200)
	width, height, imageWidth, imageHeight := 320, 180, 640, 480
	label, path, thumbnail := "gauge", "/v0/records/rec/versions/ver/parts/audio/content", "https://example.test/thumb.png"
	accepted := time.Date(2026, 10, 2, 3, 4, 5, 123456789, time.FixedZone("west", -7*3600))
	expires := time.Date(2026, 10, 2, 4, 4, 5, 0, time.UTC)
	modality := transport.ModalityAudio
	excluded := []transport.CorpusExclusion{{CorpusId: "corpus-a", Fields: []string{"actions", "corpora"}}}
	profiles := []transport.SearchProfileUsage{{Profile: "p", PluginVersion: "v", Rounds: 2, PaidCalls: 1, CostCents: 12.5}}
	degraded := []transport.SearchDegradation{{Reason: "vectors_unavailable", CorpusIds: []string{"corpus-a", "corpus-b"}}}

	text := "line one\nline two\t<tag> & \"quoted\" \\ slash \u2028 \u2029 café 🌊 \xff"
	makeHit := func() searchResponseHit {
		return searchResponseHit{
			AcceptedAt:             &accepted,
			Availability:           transport.Availability{IsCurrent: true, Searchable: true, State: "retrieval_ready"},
			CommonMetadata:         json.RawMessage(`{ "html" : "<script>&</script>" , "n" : 1e10 }`),
			EmbeddingArtifactId:    "embedding-1",
			Excerpt:                transport.SearchExcerpt{CoordinateSystem: "unicode_codepoint", End: 42, Start: 3, Text: text},
			Explanation:            "bm25 <match> & more",
			Media:                  &transport.SearchHitMedia{BlobId: "blob-1", ContentPath: &path, DurationMs: &duration, Height: &height, MediaType: "audio/mpeg", Modality: &modality, PartKey: "audio", ThumbnailExpiresAt: &expires, ThumbnailUrl: &thumbnail, Width: &width},
			Modality:               transport.ModalityImage,
			PartKey:                "body",
			PassageText:            text,
			ProjectionGenerationId: "generation-1",
			Rank:                   1,
			RecordId:               "record-1",
			Region:                 &transport.ImageRegion{CoordinateSystem: "normalized_bbox", Height: 0.5, ImageHeight: &imageHeight, ImageWidth: &imageWidth, Label: &label, Width: 0.25, X: 0.125, Y: 0.0625},
			SegmentId:              "segment-1",
			SegmentationId:         "segmentation-1",
			Source:                 &transport.SourceIdentity{CorpusId: "corpus-a", Namespace: "survey", RecordKey: "key-1"},
			SourceExcerpts:         []searchResponseExcerpt{{CoordinateSystem: "unicode_codepoint", End: 42, PartKey: "body", Start: 3, Text: text}},
			Temporal:               &transport.SearchHitTemporal{EndMs: 500, StartMs: 100, Unit: "milliseconds"},
			Title:                  "Harbour \u2028 survey",
			VectorSpaceId:          "text@1",
			VersionId:              "version-1",
		}
	}
	minimal := searchResponseHit{
		Availability:           transport.Availability{},
		Excerpt:                transport.SearchExcerpt{CoordinateSystem: "unicode_codepoint"},
		ProjectionGenerationId: "",
		SegmentId:              "",
		SegmentationId:         "",
		VersionId:              "",
	}

	responses := map[string]searchResponse{
		"empty": {},
		"full": {
			SearchResponse: transport.SearchResponse{
				ExcludedCorpora:  &excluded,
				RetrievalProfile: transport.SearchProfile{Name: "default", Version: "plugin:p@1/default", Degraded: &degraded},
				Usage: &transport.SearchUsage{CostCents: 1.25, ElapsedMs: 9, PaidCalls: 2, Phases: &transport.SearchPhases{
					CoverageMs: 1, HydrationMs: 2, IndexQueryMs: 3, PluginRoundsMs: 4, QueryEncodingMs: 5, RoutingMs: 6,
				}, Profiles: &profiles, Rounds: 3},
			},
			Items: []searchResponseHit{makeHit(), minimal},
		},
		"empty items": {Items: []searchResponseHit{}},
		"empty excerpt text": {Items: []searchResponseHit{{
			Availability:           transport.Availability{State: "retrieval_ready"},
			Excerpt:                transport.SearchExcerpt{CoordinateSystem: "unicode_codepoint", Text: "anchor"},
			ProjectionGenerationId: "generation",
			SegmentId:              "segment",
			SegmentationId:         "segmentation",
			SourceExcerpts:         []searchResponseExcerpt{{CoordinateSystem: "unicode_codepoint", Text: ""}},
			VersionId:              "version",
		}}},
	}

	for name, response := range responses {
		t.Run(name, func(t *testing.T) {
			var legacy bytes.Buffer
			if err := json.NewEncoder(&legacy).Encode(response); err != nil {
				t.Fatal(err)
			}
			got := append(appendSearchResponse(nil, response, nil), '\n')
			if !bytes.Equal(got, legacy.Bytes()) {
				t.Fatalf("wire mismatch\n got: %s\nwant: %s", got, legacy.Bytes())
			}
		})
	}
}

func TestSendSearchMatchesSend(t *testing.T) {
	response := searchResponse{
		RetrievalProfile: transport.SearchProfile{Name: "default", Version: "v"},
		Items:            searchHitsToTransport(searchAdmissionPerfFixtureHits(2)),
	}
	legacy, got := httptest.NewRecorder(), httptest.NewRecorder()
	send(legacy, http.StatusOK, response)
	sendSearch(got, response)
	if got.Code != legacy.Code || got.Header().Get("Content-Type") != legacy.Header().Get("Content-Type") {
		t.Fatalf("status/header mismatch: got %d %q, want %d %q", got.Code, got.Header().Get("Content-Type"), legacy.Code, legacy.Header().Get("Content-Type"))
	}
	if !bytes.Equal(got.Body.Bytes(), legacy.Body.Bytes()) {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", got.Body.Bytes(), legacy.Body.Bytes())
	}
}

func BenchmarkSearchWireEncode(b *testing.B) {
	hits := searchAdmissionPerfFixtureHits(50)
	response := searchResponse{
		RetrievalProfile: transport.SearchProfile{Name: "default", Version: "v"},
		Items:            searchHitsToTransport(hits),
	}
	b.Run("json_encoder", func(b *testing.B) {
		b.ReportAllocs()
		w := &discardResponseWriter{header: make(http.Header, 4)}
		for b.Loop() {
			w.status = 0
			send(w, http.StatusOK, response)
		}
	})
	b.Run("wire_encoder", func(b *testing.B) {
		b.ReportAllocs()
		w := &discardResponseWriter{header: make(http.Header, 4)}
		for b.Loop() {
			w.status = 0
			sendSearch(w, response)
		}
	})
}

func TestSearchWirePrimitivesParity(t *testing.T) {
	var allBytes strings.Builder
	for b := 0; b < 256; b++ {
		allBytes.WriteByte(byte(b))
	}
	for _, s := range []string{
		"", "plain ASCII", "quote \" and backslash \\", "html <script>&</script>",
		"controls \x00\x01\b\f\n\r\t\x1f\x7f", "unicode café 🌊 —",
		"separators \u2028 \u2029", "\xff\xfe invalid", allBytes.String(),
	} {
		want, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := appendJSONString(nil, s); !bytes.Equal(got, want) {
			t.Fatalf("string %q: got %s, want %s", s, got, want)
		}
	}

	for _, f := range []float32{0, -0, 0.1, 1.5, 12.5, 1e-7, 1e-6, 1e10, 1e21, math.MaxFloat32, -math.MaxFloat32} {
		want, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if got := appendJSONFloat32(nil, f); !bytes.Equal(got, want) {
			t.Fatalf("float32 %v: got %s, want %s", f, got, want)
		}
	}

	for _, tm := range []time.Time{
		{},
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.FixedZone("west", -7*3600)),
		time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC),
		time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		want, err := json.Marshal(tm)
		if err != nil {
			if got := appendJSONTime(nil, tm); string(got) != "null" {
				t.Fatalf("time %v: got %s, want null", tm, got)
			}
			continue
		}
		if got := appendJSONTime(nil, tm); !bytes.Equal(got, want) {
			t.Fatalf("time %v: got %s, want %s", tm, got, want)
		}
	}

	for _, raw := range []string{
		`{"x":1}`, ` { "x" : [ 1 , 2 ] } `, `{"html":"<&>"}`,
		`{"n":1e10,"esc":"\u0041","slash":"a\/b"}`, `{"city":"Zürich","note":"🌊"}`,
		"{\"sep\":\"\u2028\"}",
	} {
		want, err := json.Marshal(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := appendJSONRaw(nil, []byte(raw)); !bytes.Equal(got, want) {
			t.Fatalf("raw %s: got %s, want %s", raw, got, want)
		}
	}
}
