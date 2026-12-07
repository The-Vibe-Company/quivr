package plugins_test

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

func buildSegmentAndEmbed768Fixture(tb testing.TB, numSegments int) ([]byte, plugins.IngestionRequestView, *plugins.Manifest) {
	tb.Helper()
	const (
		spaceID = "text.embed.gemma"
		dims    = 768
	)
	manifest := &plugins.Manifest{
		ID:      "text.embed",
		Version: "1.2.0",
		Compatibility: plugins.Compatibility{
			Engine:    ">=0.1.0 <0.3.0",
			PluginAPI: ">=0.18.0 <0.19.0",
		},
		Contributions: plugins.Contributions{
			Ingestion: &plugins.Ingestion{
				Spaces: map[string]plugins.VectorSpace{
					spaceID: {
						Version:         "1",
						Model:           "google/embeddinggemma-2",
						Dimensions:      dims,
						Metric:          "cosine",
						Indexes:         []string{"text"},
						QueryModalities: []string{"text"},
					},
				},
				Limits: plugins.IngestionLimits{
					MaxSegments:      256,
					MaxResponseBytes: plugins.EngineMaxResponseBytes,
				},
			},
		},
	}

	parts := make([]plugins.IngestionPart, numSegments)
	type benchSegment struct {
		PartKey     string               `json:"part_key"`
		Start       int                  `json:"start"`
		End         int                  `json:"end"`
		Vectors     map[string][]float64 `json:"vectors"`
		LexicalText string               `json:"lexical_text,omitempty"`
	}
	segments := make([]benchSegment, numSegments)
	for i := range numSegments {
		partKey := fmt.Sprintf("body-%02d", i)
		text := fmt.Sprintf("Segment %02d %s", i, strings.Repeat("vector indexing throughput ", 12))
		parts[i] = plugins.IngestionPart{Key: partKey, Role: "body", Text: text}

		vec := make([]float64, dims)
		for d := range dims {
			vec[d] = math.Round((float64((i*dims+d)%2000-1000)/10000.0)*1e6) / 1e6
		}
		if vec[0] == 0 {
			vec[0] = 0.123456
		}
		segments[i] = benchSegment{
			PartKey:     partKey,
			Start:       0,
			End:         len([]rune(text)),
			Vectors:     map[string][]float64{spaceID: vec},
			LexicalText: text,
		}
	}

	raw, err := json.Marshal(struct {
		Segments []benchSegment `json:"segments"`
	}{Segments: segments})
	if err != nil {
		tb.Fatal(err)
	}
	view := plugins.IngestionRequestView{
		Parts:  parts,
		Spaces: []string{spaceID},
	}
	if issues := plugins.CheckSegmentAndEmbedOutput(raw, view, manifest); len(issues) > 0 {
		tb.Fatalf("benchmark fixture invalid: %+v", issues)
	}
	return raw, view, manifest
}

func BenchmarkCheckSegmentAndEmbedOutput768(b *testing.B) {
	raw, view, manifest := buildSegmentAndEmbed768Fixture(b, 16)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		issues := plugins.CheckSegmentAndEmbedOutput(raw, view, manifest)
		if len(issues) > 0 {
			b.Fatalf("unexpected issues: %+v", issues)
		}
	}
}

func BenchmarkDecodeSegmentAndEmbed768(b *testing.B) {
	raw, _, _ := buildSegmentAndEmbed768Fixture(b, 16)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		ans, err := plugins.DecodeSegmentAndEmbed(raw)
		if err != nil || len(ans.Segments) != 16 {
			b.Fatalf("unexpected decode result: len=%d err=%v", len(ans.Segments), err)
		}
	}
}

func BenchmarkCheckAndDecodeSegmentAndEmbed768(b *testing.B) {
	raw, view, manifest := buildSegmentAndEmbed768Fixture(b, 16)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		ans, issues := plugins.CheckAndDecodeSegmentAndEmbed(raw, view, manifest)
		if len(issues) > 0 || len(ans.Segments) != 16 {
			b.Fatalf("unexpected result: len=%d issues=%+v", len(ans.Segments), issues)
		}
		for _, seg := range ans.Segments {
			for _, vec := range seg.Vectors {
				if len(vec) != 768 {
					b.Fatalf("unexpected vector length %d", len(vec))
				}
			}
		}
	}
}
