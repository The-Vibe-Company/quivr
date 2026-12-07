package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

// Search responses have a public limit of 50. This benchmark also exercises
// the mapper and encoder directly with 100 hits to measure their scaling.
func BenchmarkSearchResponse(b *testing.B) {
	for _, k := range []int{50, 100} {
		b.Run(fmt.Sprintf("K%d", k), func(b *testing.B) {
			hits := make([]retrieval.Hit, k)
			for i := range hits {
				passage := fmt.Sprintf("%03d — %s", i, strings.Repeat("Stream level, east bank and coastal survey. ", 25))
				source := content.SourceRange{PartKey: "body", End: len([]rune(passage))}
				hits[i].Hydrated = content.Hydrated{
					RecordID: fmt.Sprintf("record-%03d", i), VersionID: fmt.Sprintf("version-%03d", i),
					CorpusID: "corpus", Namespace: "survey", RecordKey: fmt.Sprint(i), Title: "Water level survey",
					CommonMetadata: json.RawMessage(`{"score":9223372036854775807,"tags":["flooding","river"],"published":true}`),
					Segment: content.Segment{ID: fmt.Sprintf("segment-%03d", i), PartKey: "body", Text: passage, End: source.End,
						SourceExcerpts: []content.SourceExcerpt{{SourceRange: source, Text: passage}}},
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				response := transport.SearchResponse{Items: searchHitsToTransport(hits)}
				if err := json.NewEncoder(io.Discard).Encode(response); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
