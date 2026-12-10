package content_test

import (
	"encoding/json"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"reflect"
	"testing"
)

// Owns typed JSON pointer extraction; a filter-only mapping or a normalized
// date can regress without changing any projected text.
func TestProjectionMetadataUsesTypedPointersAndOmitsMistypedValues(t *testing.T) {
	v := content.Version{Extensions: content.Extensions{"quivr.metadata": {SchemaVersion: "1", Data: map[string]any{"language": "en", "tags": []any{"weather", "science"}, "published_at": "2026-10-01T14:30:00.123456+02:00"}}}, Provenance: map[string]any{"urgency": 2.0, "flag": true, "bad": "3"}}
	fields := []corpus.Field{{Name: "urgency", Type: "number", SourcePointer: "/provenance/urgency", Roles: []string{"filter"}}, {Name: "flag", Type: "boolean", SourcePointer: "/provenance/flag", Roles: []string{"filter"}}, {Name: "bad", Type: "number", SourcePointer: "/provenance/bad", Roles: []string{"filter"}}}
	got := content.ProjectionMetadata(v, fields)
	want := map[string]any{"metadata.language": "en", "metadata.tags": []string{"weather", "science"}, "metadata.published_at": "2026-10-01T12:30:00.123Z", "urgency": 2.0, "flag": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("projected metadata = %#v; want %#v", got, want)
	}
}

// Filter values resolve from the canonical JSON view: typed Go values are
// normalized, json.Number stays numeric and whole sections are addressable.
func TestProjectionMetadataResolvesCanonicalSourceView(t *testing.T) {
	v := content.Version{Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{{Key: "t", Role: "title", Content: content.Text{Kind: "text", Text: "Title"}}}},
		Extensions: content.Extensions{"quivr.metadata": {SchemaVersion: "1", Data: map[string]any{"tags": []string{"a", "b"}, "author": []any{"x", 1.0}, "language": 5}}},
		Provenance: map[string]any{"count": 3, "ratio": json.Number("1.5"), "parts": []any{map[string]any{"n": "z"}, map[string]any{"n": []any{"y"}}}}}
	fields := []corpus.Field{
		{Name: "count", Type: "number", SourcePointer: "/provenance/count", Roles: []string{"filter"}},
		{Name: "ratio", Type: "number", SourcePointer: "/provenance/ratio", Roles: []string{"filter"}},
		{Name: "names", Type: "string_array", SourcePointer: "/provenance/parts", ValuePointer: "/n", Roles: []string{"filter"}},
		{Name: "kind", Type: "string", SourcePointer: "/manifest/kind", Roles: []string{"filter"}},
		{Name: "schema", Type: "string", SourcePointer: "/extensions/quivr.metadata/schema_version", Roles: []string{"filter"}},
		{Name: "titles", Type: "string_array", PartRole: "title", Roles: []string{"filter"}},
		{Name: "absent", Type: "string", SourcePointer: "/provenance/absent", Roles: []string{"filter"}},
	}
	got := content.ProjectionMetadata(v, fields)
	want := map[string]any{"metadata.tags": []string{"a", "b"}, "count": 3.0, "ratio": 1.5, "names": []string{"z", "y"}, "kind": "manifest", "schema": "1", "titles": []string{"Title"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("projected metadata = %#v; want %#v", got, want)
	}
}

func BenchmarkProjectionMetadata(b *testing.B) {
	v, _, fields := benchVersion()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		content.ProjectionMetadata(v, fields)
	}
}
