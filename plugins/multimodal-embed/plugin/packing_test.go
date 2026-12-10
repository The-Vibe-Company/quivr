package plugin

import (
	"strings"
	"testing"
)

const embeddingGemma2DocumentTemplate = "title: {title} | text: {text}"

// legacyDocumentInput is the previous strings.NewReplacer implementation,
// kept as the byte-parity reference.
func legacyDocumentInput(c configuration, title, body string) string {
	if c.TitleSource == "inline" && title != "" {
		body = title + sourceSeparator + body
		title = ""
	}
	if title == "" {
		title = "none"
	}
	return strings.NewReplacer("{prefix}", c.DocumentPrefix, "{title}", title, "{text}", body).Replace(c.DocumentTemplate)
}

// legacyParagraphText is the previous unsized strings.Builder implementation.
func legacyParagraphText(group []paragraph) string {
	var b strings.Builder
	for i, p := range group {
		if i > 0 && (p.key != group[i-1].key || p.start != group[i-1].end) {
			b.WriteString(sourceSeparator)
		}
		b.WriteString(p.text)
	}
	return b.String()
}

func TestDocumentInputEmbeddingGemma2Format(t *testing.T) {
	c := configuration{DocumentTemplate: embeddingGemma2DocumentTemplate, TitleSource: "title"}
	if got, want := c.documentInput("Harbor vote", "The council met."), "title: Harbor vote | text: The council met."; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got, want := c.documentInput("", "Body only."), "title: none | text: Body only."; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	c.TitleSource = "inline"
	if got, want := c.documentInput("Harbor vote", "The council met."), "title: none | text: Harbor vote\n\nThe council met."; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestDocumentInputByteParity(t *testing.T) {
	templates := []string{
		embeddingGemma2DocumentTemplate,
		"{prefix}{text}",
		"{prefix}title: {title} | text: {text}",
		"{text}",
		"{text}{text}{title}{title}{prefix}{prefix}",
		"{{text}}",
		"{{title}",
		"{",
		"}{",
		"{tex{text}",
		"{prefi{prefix}x}",
		"",
		"plain template without placeholders",
		"ünïcödé {title} — 日本語 {text} ✓",
		"{titl}{tex}{prefix",
	}
	values := []string{
		"",
		"plain",
		"{prefix}",
		"{title}",
		"{text}",
		"{text}{title}{prefix}",
		"{{text}}",
		"{",
		"brace { in } middle",
		"ünïcödé — 日本語",
		"line\n\nbreak",
		"none",
	}
	for _, tmpl := range templates {
		for _, src := range []string{"title", "inline", "none"} {
			for _, prefix := range values {
				for _, title := range values {
					for _, body := range values {
						c := configuration{DocumentTemplate: tmpl, DocumentPrefix: prefix, TitleSource: src}
						got := c.documentInput(title, body)
						want := legacyDocumentInput(c, title, body)
						if got != want {
							t.Fatalf("template=%q source=%q prefix=%q title=%q body=%q: got %q want %q", tmpl, src, prefix, title, body, got, want)
						}
					}
				}
			}
		}
	}
}

func TestDocumentInputNoRecursiveExpansion(t *testing.T) {
	c := configuration{DocumentTemplate: "{prefix}title: {title} | text: {text}", DocumentPrefix: "{title}", TitleSource: "title"}
	got := c.documentInput("{text}", "{prefix}")
	if want := "{title}title: {text} | text: {prefix}"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestDocumentInputExactCapacity(t *testing.T) {
	got := expandDocumentTemplate(embeddingGemma2DocumentTemplate, "", "Harbor vote", "The council met.")
	if allocs := testing.AllocsPerRun(100, func() {
		got = expandDocumentTemplate(embeddingGemma2DocumentTemplate, "", "Harbor vote", "The council met.")
	}); allocs != 1 {
		t.Fatalf("allocs = %v, want 1", allocs)
	}
	if want := "title: Harbor vote | text: The council met."; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestParagraphTextByteParity(t *testing.T) {
	groups := [][]paragraph{
		nil,
		{},
		{{key: "body", start: 0, end: 5, text: "Hello"}},
		{{key: "body", start: 0, end: 7, text: "Hello\n\n"}, {key: "body", start: 7, end: 12, text: "World"}},
		{{key: "body", start: 0, end: 5, text: "Hello"}, {key: "body", start: 9, end: 14, text: "World"}},
		{{key: "a", start: 0, end: 5, text: "Hello"}, {key: "b", start: 5, end: 10, text: "World"}},
		{{key: "a", start: 0, end: 3, text: "日本語"}, {key: "a", start: 3, end: 4, text: ""}, {key: "b", start: 0, end: 2, text: "ü!"}, {key: "b", start: 2, end: 3, text: "x"}},
	}
	for i, g := range groups {
		if got, want := paragraphText(g), legacyParagraphText(g); got != want {
			t.Fatalf("group %d: got %q want %q", i, got, want)
		}
	}
}

func TestParagraphTextAllocations(t *testing.T) {
	single := []paragraph{{key: "body", start: 0, end: 5, text: "Hello"}}
	if allocs := testing.AllocsPerRun(100, func() { _ = paragraphText(single) }); allocs != 0 {
		t.Fatalf("single paragraph allocs = %v, want 0", allocs)
	}
	multi := benchParagraphGroup(8)
	if allocs := testing.AllocsPerRun(100, func() { _ = paragraphText(multi) }); allocs != 1 {
		t.Fatalf("multi paragraph allocs = %v, want 1", allocs)
	}
}

func benchParagraphGroup(n int) []paragraph {
	text := strings.Repeat("The harbor council approved the budget after a long debate. ", 4) + "\n\n"
	out := make([]paragraph, n)
	start := 0
	for i := range out {
		key := "body"
		if i%3 == 2 {
			start += 3 // non-adjacent range forces a separator
		}
		out[i] = paragraph{key: key, start: start, end: start + len(text), text: text}
		start += len(text)
	}
	return out
}

var benchSink string

func benchDocumentInputArgs() (configuration, string, string) {
	c := configuration{DocumentTemplate: embeddingGemma2DocumentTemplate, TitleSource: "title"}
	return c, "Harbor council approves budget", strings.Repeat("The harbor council approved the budget after a long debate. ", 16)
}

func BenchmarkDocumentInputLegacyReplacer(b *testing.B) {
	c, title, body := benchDocumentInputArgs()
	b.ReportAllocs()
	for b.Loop() {
		benchSink = legacyDocumentInput(c, title, body)
	}
}

func BenchmarkDocumentInputSinglePass(b *testing.B) {
	c, title, body := benchDocumentInputArgs()
	b.ReportAllocs()
	for b.Loop() {
		benchSink = c.documentInput(title, body)
	}
}

func BenchmarkParagraphTextLegacySingle(b *testing.B) {
	g := benchParagraphGroup(1)
	b.ReportAllocs()
	for b.Loop() {
		benchSink = legacyParagraphText(g)
	}
}

func BenchmarkParagraphTextPresizedSingle(b *testing.B) {
	g := benchParagraphGroup(1)
	b.ReportAllocs()
	for b.Loop() {
		benchSink = paragraphText(g)
	}
}

func BenchmarkParagraphTextLegacyMulti(b *testing.B) {
	g := benchParagraphGroup(12)
	b.ReportAllocs()
	for b.Loop() {
		benchSink = legacyParagraphText(g)
	}
}

func BenchmarkParagraphTextPresizedMulti(b *testing.B) {
	g := benchParagraphGroup(12)
	b.ReportAllocs()
	for b.Loop() {
		benchSink = paragraphText(g)
	}
}
