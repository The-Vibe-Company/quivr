package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func BenchmarkEncodeBatchWordCounter(b *testing.B) {
	inputs := make([]tokenInput, 0, 32)
	for i := range 16 {
		body := fmt.Sprintf("para%02d %s", i, strings.TrimSpace(strings.Repeat("embedding token throughput ", 40)))
		inputs = append(inputs,
			tokenInput{Text: body, Special: false},
			tokenInput{Text: "title: Benchmark Document | text: " + body, Special: true},
		)
	}
	var counter wordCounter
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := encodeBatch(ctx, counter, inputs)
		if err != nil || len(out) != len(inputs) {
			b.Fatalf("encodeBatch: len=%d err=%v", len(out), err)
		}
	}
}

func BenchmarkPackedSegmentsByteCounter(b *testing.B) {
	c := testConfig("openai", "http://127.0.0.1:9")
	c.Model = "google/embeddinggemma-2"
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.BodyTokens = 512
	c.MaxTokens = 1024
	c.MaxChunks = 32
	c.RebalanceTail = false

	parts := []quivrplugin.IngestPart{
		{Key: "title", Role: "title", Text: "Throughput Benchmark Article"},
	}
	for i := range 16 {
		parts = append(parts, quivrplugin.IngestPart{
			Key:  fmt.Sprintf("p%02d", i),
			Role: "body",
			Text: fmt.Sprintf("Paragraph %02d %s", i, strings.Repeat("distributed vector search indexing ", 10)),
		})
	}
	ctx := context.Background()
	var counter byteCounter
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		segs, _, _, err := c.packedSegments(ctx, parts, counter)
		if err != nil || len(segs) == 0 {
			b.Fatalf("packedSegments: len=%d err=%v", len(segs), err)
		}
	}
}

// newFakeLocalTokenizer runs the real tokenizerSource script inside a Python
// subprocess with a lightweight synthetic tokenizers module so tests and
// benchmarks exercise the exact IPC protocol without needing external wheels.
func newFakeLocalTokenizer(tb testing.TB) *localTokenizer {
	tb.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		tb.Fatal(err)
	}
	dir := tb.TempDir()
	modelPath := filepath.Join(dir, "tokenizer.json")
	modelData := []byte(`{"synthetic":"embeddinggemma-2"}`)
	if err := os.WriteFile(modelPath, modelData, 0600); err != nil {
		tb.Fatal(err)
	}
	sum := sha256.Sum256(modelData)

	// Stub tokenizers package loaded by the real tokenizerSource script.
	stubMod := filepath.Join(dir, "tokenizers.py")
	stubSource := `
__version__ = '0.23.2'
class _Enc:
    def __init__(self, ids, offsets):
        self.ids = ids
        self.offsets = offsets
class Tokenizer:
    @classmethod
    def from_str(cls, s):
        return cls()
    def no_truncation(self):
        pass
    def no_padding(self):
        pass
    def encode(self, text, add_special_tokens=False):
        n = len(text)
        step = 4
        offsets = [[i, min(i + step, n)] for i in range(0, n, step)]
        ids = list(range(len(offsets)))
        if add_special_tokens:
            ids = [1] + ids + [2]
            offsets = [[0, 0]] + offsets + [[0, 0]]
        return _Enc(ids, offsets)
    def encode_batch(self, texts, add_special_tokens=False):
        return [self.encode(text, add_special_tokens) for text in texts]
`
	if err := os.WriteFile(stubMod, []byte(stubSource), 0600); err != nil {
		tb.Fatal(err)
	}
	wrapper := filepath.Join(dir, "python-wrapper")
	wrapperSource := fmt.Sprintf("#!/bin/sh\nPYTHONPATH=%q exec %q \"$@\"\n", dir, python)
	if err := os.WriteFile(wrapper, []byte(wrapperSource), 0700); err != nil {
		tb.Fatal(err)
	}
	tok := newLocalTokenizer(tokenizerConfiguration{
		Python: wrapper,
		Model:  modelPath,
		SHA256: hex.EncodeToString(sum[:]),
	}, 1, slog.New(slog.DiscardHandler))
	tb.Cleanup(tok.Close)
	<-tok.ready
	return tok
}

func BenchmarkLocalTokenizerSpecialIPC(b *testing.B) {
	tok := newFakeLocalTokenizer(b)
	inputs := make([]tokenInput, 32)
	for i := range inputs {
		inputs[i] = tokenInput{
			Text:    fmt.Sprintf("title: Document %02d | text: %s", i, strings.Repeat("embedding throughput measurement ", 30)),
			Special: true,
		}
	}
	ctx := context.Background()
	if out, err := encodeBatch(ctx, tok, inputs); err != nil || len(out) != len(inputs) {
		b.Fatalf("warmup failed: len=%d err=%v", len(out), err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := encodeBatch(ctx, tok, inputs)
		if err != nil || len(out) != len(inputs) {
			b.Fatalf("encodeBatch failed: len=%d err=%v", len(out), err)
		}
	}
}

// BenchmarkPackedSegmentsLocalTokenizer packs a 16-paragraph article through
// the real helper protocol, where body offsets dominate the answer size.
func BenchmarkPackedSegmentsLocalTokenizer(b *testing.B) {
	c := testConfig("openai", "http://127.0.0.1:9")
	c.Model = "google/embeddinggemma-2"
	c.DocumentTemplate = "title: {title} | text: {text}"
	c.BodyTokens = 512
	c.MaxTokens = 1024
	c.MaxChunks = 32
	c.RebalanceTail = false
	parts := []quivrplugin.IngestPart{{Key: "title", Role: "title", Text: "Throughput Benchmark Article"}}
	for i := range 16 {
		parts = append(parts, quivrplugin.IngestPart{
			Key:  fmt.Sprintf("p%02d", i),
			Role: "body",
			Text: fmt.Sprintf("Paragraph %02d %s", i, strings.Repeat("distributed vector search indexing ", 40)),
		})
	}
	tok := newFakeLocalTokenizer(b)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		segs, _, _, err := c.packedSegments(ctx, parts, tok)
		if err != nil || len(segs) == 0 {
			b.Fatalf("packedSegments: len=%d err=%v", len(segs), err)
		}
	}
}
