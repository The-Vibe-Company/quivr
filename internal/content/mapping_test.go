package content_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

func mappedVersion() (content.Version, content.Segmentation) {
	v := content.Version{ID: "v1", Manifest: content.Manifest{Kind: "manifest", Parts: []content.Part{
		{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: "Plain title"}},
		{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "First. Second."}},
	}}, Extensions: content.Extensions{"example.editorial": {SchemaVersion: "1", Data: map[string]any{
		"headline": "Structured headline",
		"summary":  "Structured summary",
		"subjects": []any{"alpha", "beta"},
		"score":    3.5,
	}}}, Provenance: map[string]any{"a/b": "escaped", "list": []any{"one", 2.0}}}
	seg := content.Segmentation{ID: "s1", VersionID: "v1", Segments: []content.Segment{
		{ID: "p0", PartKey: "body", Text: "First.", Title: "Plain title", Derivation: content.SegmentDerivation{Ordinal: 0}},
		{ID: "p1", PartKey: "body", Text: "Second.", Title: "Plain title", Derivation: content.SegmentDerivation{Ordinal: 1}},
	}}
	return v, seg
}

func search(name, pointer, typ string) corpus.Field {
	return corpus.Field{Name: name, SourcePointer: pointer, Type: typ, Roles: []string{"search"}}
}

func TestProjectionTextWithoutMappingIsCanonical(t *testing.T) {
	v, seg := mappedVersion()
	texts, skipped := content.ProjectionText(v, seg, nil)
	if skipped != 0 || len(texts) != 2 || texts[0] != (content.SegmentText{Title: "Plain title", Body: "First."}) || texts[1] != (content.SegmentText{Title: "Plain title", Body: "Second."}) {
		t.Fatalf("unmapped projection changed: %+v %d", texts, skipped)
	}
}

func TestProjectionTextAppliesMappingOncePerVersion(t *testing.T) {
	v, seg := mappedVersion()
	fields := []corpus.Field{
		search("title", "/extensions/example.editorial/data/headline", "string"),
		search("summary", "/extensions/example.editorial/data/summary", "string"),
		search("subjects", "/extensions/example.editorial/data/subjects", "string_array"),
		{Name: "score", SourcePointer: "/extensions/example.editorial/data/score", Type: "number", Roles: []string{"filter"}},
		search("escaped", "/provenance/a~1b", "string"),
	}
	texts, skipped := content.ProjectionText(v, seg, fields)
	if skipped != 0 {
		t.Fatalf("skipped %d", skipped)
	}
	// Mapped title replaces the projected title on every segment.
	for _, s := range texts {
		if s.Title != "Structured headline" {
			t.Fatalf("title not mapped: %+v", texts)
		}
	}
	// Other search text is placed once, on the first (title-bearing) segment,
	// after the canonical segment text; later segments stay canonical.
	if texts[0].Body != "First.\n\nStructured summary\n\nalpha\nbeta\n\nescaped" || texts[1].Body != "Second." {
		t.Fatalf("body placement: %+v", texts)
	}
}

func TestProjectionTextSkipsMissingAndMistypedValues(t *testing.T) {
	v, seg := mappedVersion()
	fields := []corpus.Field{
		search("title", "/extensions/example.editorial/data/score", "string"),
		search("missing", "/provenance/absent", "string"),
		search("mixed", "/provenance/list", "string_array"),
		search("outside", "/manifest/parts/9/content/text", "string"),
		search("part", "/manifest/parts/0/content/text", "string"),
	}
	texts, skipped := content.ProjectionText(v, seg, fields)
	if skipped != 4 {
		t.Fatalf("skipped %d want 4", skipped)
	}
	if texts[0].Title != "Plain title" || texts[0].Body != "First.\n\nPlain title" {
		t.Fatalf("fallback projection: %+v", texts)
	}
}

// Item fields use canonical Parts, not segmentation windows or model inputs.
func TestItemTextSelectors(t *testing.T) {
	v, _ := mappedVersion()
	v.Manifest.Parts = append(v.Manifest.Parts,
		content.Part{Key: "picture", Role: "caption", Content: content.Text{Kind: "text", Text: "Harbour photograph"}},
		content.Part{Key: "interview", Role: "transcript", Content: content.Text{Kind: "text", Text: "Recorded interview"}},
	)
	v.Provenance["subjects"] = []any{map[string]any{"names": []any{"science", "weather"}}, map[string]any{"names": []any{"culture"}}}
	fields := []corpus.Field{
		{Name: "headline", PartRole: "title", Type: "string", Roles: []string{"search"}},
		{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}},
		{Name: "labels", SourcePointer: "/provenance/subjects", ValuePointer: "/names", Type: "string_array", Roles: []string{"search"}},
	}
	texts := content.ItemText(v, fields)
	if texts["headline"] != "Plain title" || texts["body"] != "First. Second." || texts["labels"] != "science\nweather\nculture" || texts["caption"] != "Harbour photograph" || texts["transcript"] != "Recorded interview" {
		t.Fatalf("item fields: %+v", texts)
	}
	fields[1].PartKeyPrefix = "missing"
	if content.ItemText(v, fields)["body"] != "" {
		t.Fatal("Part prefix ignored")
	}
}

// Pointer resolution must match the canonical JSON source view exactly:
// typed Go values, nil sections, whole-section pointers, escaped tokens and
// invalid UTF-8 resolve to what a JSON round trip of the Version would yield.
func TestMappingResolvesCanonicalSourceView(t *testing.T) {
	v, seg := mappedVersion()
	v.Manifest.Parts = append(v.Manifest.Parts,
		content.Part{Key: "body-2", Role: "body", Content: content.Text{Kind: "text", Text: "Third."}},
		content.Part{Key: "note", Role: "note", Content: content.Text{Kind: "text", Text: "bad\xffbyte"}},
	)
	v.Extensions["example.typed"] = content.Extension{SchemaVersion: "2", Data: map[string]any{
		"labels": []string{"x", "y"},
		"nested": map[string]string{"k": "nested value"},
		"count":  7,
		"empty":  []any{},
		"none":   []any(nil),
	}}
	v.Extensions["example.nil"] = content.Extension{SchemaVersion: "3"}
	v.Provenance["people"] = []map[string]any{{"name": []string{"ada", "alan"}}, {"name": "grace"}, {"other": 1}}
	fields := []corpus.Field{
		search("labels", "/extensions/example.typed/data/labels", "string_array"),
		search("nested", "/extensions/example.typed/data/nested/k", "string"),
		search("count", "/extensions/example.typed/data/count", "string"),
		search("empty", "/extensions/example.typed/data/empty", "string_array"),
		search("none", "/extensions/example.typed/data/none", "string_array"),
		search("nil-data", "/extensions/example.nil/data/x", "string"),
		search("schema", "/extensions/example.typed/schema_version", "string"),
		search("whole-ext", "/extensions/example.typed", "string"),
		search("missing-ext", "/extensions/absent/data/x", "string"),
		search("kind", "/manifest/kind", "string"),
		search("part-text", "/manifest/parts/2/content/text", "string"),
		search("bad-index", "/manifest/parts/02/content/text", "string"),
		search("invalid-utf8", "/manifest/parts/3/content/text", "string"),
		search("unknown-root", "/elsewhere/x", "string"),
		search("bad-pointer", "provenance/a~1b", "string"),
		{Name: "people", SourcePointer: "/provenance/people", ValuePointer: "/name", Type: "string_array", Roles: []string{"search"}},
		{Name: "bodies", PartRole: "body", Type: "string_array", Roles: []string{"search"}},
		{Name: "prefixed", PartRole: "body", PartKeyPrefix: "body-", Type: "string", Roles: []string{"search"}},
		{Name: "notes", PartRole: "note", Type: "string", Roles: []string{"search"}},
		{Name: "no-role", PartRole: "absent", Type: "string", Roles: []string{"search"}},
	}
	texts, skipped := content.ProjectionText(v, seg, fields)
	wantBody := "First.\n\nx\ny\n\nnested value\n\n2\n\nmanifest\n\nThird.\n\nbad\ufffdbyte\n\nada\nalan\ngrace\n\nFirst. Second.\nThird.\n\nThird.\n\nbad\ufffdbyte"
	if skipped != 10 || texts[0].Title != "Plain title" || texts[0].Body != wantBody || texts[1].Body != "Second." {
		t.Fatalf("projection = %q %d", texts, skipped)
	}
	got := content.ItemText(v, fields)
	want := map[string]string{
		"title": "Plain title", "body": "First. Second.\n\nThird.", "labels": "x\ny", "nested": "nested value",
		"schema": "2", "kind": "manifest", "part-text": "Third.", "invalid-utf8": "bad\ufffdbyte",
		"people": "ada\nalan\ngrace", "bodies": "First. Second.\nThird.", "prefixed": "Third.", "notes": "bad\ufffdbyte",
	}
	if len(got) != len(want) {
		t.Fatalf("item text = %q", got)
	}
	for k, w := range want {
		if got[k] != w {
			t.Fatalf("item text %q = %q; want %q (all %q)", k, got[k], w, got)
		}
	}
}

func benchVersion() (content.Version, content.Segmentation, []corpus.Field) {
	parts := []content.Part{{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: "Quarterly weather review"}}}
	seg := content.Segmentation{ID: "s1", VersionID: "v1"}
	body := strings.Repeat("Rain fell across the northern valleys while the coast stayed dry. ", 16)
	for i := 0; i < 24; i++ {
		key := "body-" + strconv.Itoa(i)
		parts = append(parts, content.Part{Key: key, Role: "body", Content: content.Text{Kind: "text", Text: body}})
		seg.Segments = append(seg.Segments, content.Segment{ID: "p" + strconv.Itoa(i), PartKey: key, Text: body, Title: "Quarterly weather review", Derivation: content.SegmentDerivation{Ordinal: i}})
	}
	v := content.Version{ID: "v1", Manifest: content.Manifest{Kind: "manifest", Parts: parts}, Extensions: content.Extensions{
		"quivr.metadata":    {SchemaVersion: "1", Data: map[string]any{"language": "en", "source_type": "report", "tags": []any{"weather", "science"}, "author": []any{"Ada"}, "published_at": "2026-10-01T14:30:00Z"}},
		"example.editorial": {SchemaVersion: "1", Data: map[string]any{"headline": "Structured headline", "summary": "Structured summary", "subjects": []any{"alpha", "beta"}, "score": 3.5}},
	}, Provenance: map[string]any{"desk": "science", "urgency": 2.0, "people": []any{map[string]any{"name": "Ada"}, map[string]any{"name": "Alan"}}}}
	fields := []corpus.Field{
		search("title", "/extensions/example.editorial/data/headline", "string"),
		search("summary", "/extensions/example.editorial/data/summary", "string"),
		search("subjects", "/extensions/example.editorial/data/subjects", "string_array"),
		{Name: "people", SourcePointer: "/provenance/people", ValuePointer: "/name", Type: "string_array", Roles: []string{"search"}},
		{Name: "score", SourcePointer: "/extensions/example.editorial/data/score", Type: "number", Roles: []string{"filter"}},
		{Name: "desk", SourcePointer: "/provenance/desk", Type: "string", Roles: []string{"filter", "search"}},
	}
	return v, seg, fields
}

func BenchmarkProjectionText(b *testing.B) {
	v, seg, fields := benchVersion()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		content.ProjectionText(v, seg, fields)
	}
}

func BenchmarkItemText(b *testing.B) {
	v, _, fields := benchVersion()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		content.ItemText(v, fields)
	}
}
