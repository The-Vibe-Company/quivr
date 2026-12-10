package httpapi

import (
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

var catalogMetadataDecodeSink []corpus.MetadataFilter

const catalogMetadataBenchFixture = `[
  {"field":"metadata.language","any_of":["en","fr","de"]},
  {"field":"metadata.tags","any_of":["finance","risk","supply-chain","q4"]},
  {"field":"metadata.published_at","gte":"2025-01-01T00:00:00Z","lte":"2026-11-28T23:59:59.999Z"},
  {"field":"priority_tier","any_of":[1,2,3]},
  {"field":"is_verified","any_of":[true]},
  {"field":"metadata.source_type","any_of":["pdf","markdown","html"]}
]`

// BenchmarkCatalogMetadataFilterDecode compares the previous double-unmarshal
// plus per-predicate schema reflection parser with the single-pass scanner.
// Run with -benchmem -count=6 for paired before/after numbers.
func BenchmarkCatalogMetadataFilterDecode(b *testing.B) {
	api, _ := newBenchAPI(b)
	validate := api.schemas["MetadataFilter"].Validate

	b.Run("legacy", func(b *testing.B) {
		if got, err := legacyDecodeCatalogMetadata(catalogMetadataBenchFixture, validate); err != nil || len(got) != 6 {
			b.Fatalf("fixture: %v %v", got, err)
		}
		b.SetBytes(int64(len(catalogMetadataBenchFixture)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, err := legacyDecodeCatalogMetadata(catalogMetadataBenchFixture, validate)
			if err != nil {
				b.Fatal(err)
			}
			catalogMetadataDecodeSink = got
		}
	})

	b.Run("optimized", func(b *testing.B) {
		if got, err := decodeCatalogMetadata(catalogMetadataBenchFixture); err != nil || len(got) != 6 {
			b.Fatalf("fixture: %v %v", got, err)
		}
		b.SetBytes(int64(len(catalogMetadataBenchFixture)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			got, err := decodeCatalogMetadata(catalogMetadataBenchFixture)
			if err != nil {
				b.Fatal(err)
			}
			catalogMetadataDecodeSink = got
		}
	})
}
