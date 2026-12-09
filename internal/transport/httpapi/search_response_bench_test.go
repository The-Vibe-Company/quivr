package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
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
				response := searchResponse{Items: searchHitsToTransport(hits)}
				if err := json.NewEncoder(io.Discard).Encode(response); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestSearchResponseCommonMetadataObject(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
	}{
		{name: "missing"},
		{name: "empty object", raw: "{ \n }"},
		{name: "null", raw: "null"},
		{name: "array", raw: "[1]"},
		{name: "malformed", raw: `{"x":}`},
		{name: "trailing token", raw: `{"x":1} null`},
		{name: "leading non-JSON space", raw: "\u00a0" + `{"x":1}`},
		{name: "large integer", raw: "\t" + `{"x":9223372036854775807}` + "\u00a0", want: `{"x":9223372036854775807}`},
		{name: "nested metadata", raw: `{"x":[{"y":"<tag>"},null]}`, want: `{"x":[{"y":"\u003ctag\u003e"},null]}`},
		{name: "invalid UTF-8", raw: "{\"x\":\"\xff\"}", want: `{"x":"�"}`},
		{name: "unpaired surrogate", raw: `{"x":"\ud800"}`, want: `{"x":"�"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := []retrieval.Hit{{Hydrated: content.Hydrated{CommonMetadata: json.RawMessage(tc.raw)}}}
			encoded, err := json.Marshal(searchHitsToTransport(hits))
			if err != nil {
				t.Fatal(err)
			}
			var items []struct {
				CommonMetadata json.RawMessage `json:"common_metadata"`
			}
			if err := json.Unmarshal(encoded, &items); err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 || string(items[0].CommonMetadata) != tc.want {
				t.Fatalf("hits JSON = %s, want common_metadata %q", encoded, tc.want)
			}
		})
	}
}
