package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func benchmarkPhoto(b *testing.B) (string, []byte) {
	b.Helper()
	path := os.Getenv("QUIVR_BENCH_PHOTO")
	if path == "" {
		b.Skip("set QUIVR_BENCH_PHOTO to a high-resolution JPEG")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	return path, raw
}

func reportLatency(b *testing.B, samples []time.Duration) {
	slices.Sort(samples)
	for _, p := range []int{50, 95} {
		b.ReportMetric(float64(samples[(len(samples)*p+99)/100-1])/float64(time.Millisecond), fmt.Sprintf("p%d-ms/op", p))
	}
}

func BenchmarkQuads70CropEncoding(b *testing.B) {
	_, raw := benchmarkPhoto(b)
	decoded, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		b.Fatal(err)
	}
	decoded = orientImage(decoded, exifOrientation(raw))
	var sizes [4]int
	var samples []time.Duration
	for b.Loop() {
		start := time.Now()
		for n, crop := range encodeImageCrops(decoded, format, raw, "image/jpeg", quads70Crops, defaultImageMaxEdge) {
			sizes[n] = len(crop.data)
		}
		samples = append(samples, time.Since(start))
	}
	var payload int
	for _, size := range sizes {
		payload += base64.StdEncoding.EncodedLen(size)
	}
	b.ReportMetric(float64(payload), "base64-B/4crops")
	var total int
	var count int
	for count < maxImagesPerRequest {
		size := sizes[count%len(sizes)]
		if total+size > maxImageRequestBytes {
			break
		}
		total += size
		count++
	}
	b.ReportMetric(float64(count), "crops/request")
	reportLatency(b, samples)
}

// Measure cold end-to-end ingestion with four text batches and one full
// frame plus four crops, over HTTP with a 15 ms provider delay per request.
func BenchmarkSegmentAndEmbedTextAndQuads70(b *testing.B) {
	path, raw := benchmarkPhoto(b)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Input []json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		delay := time.NewTimer(15 * time.Millisecond)
		defer delay.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-delay.C:
		}
		data := make([]map[string]any, len(body.Input))
		for n := range data {
			data[n] = map[string]any{"index": n, "embedding": []int{1, 0, 0, 0, 0, 0, 0, 0}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	c := testConfig("openai", server.URL)
	c.Model, c.EnableImages, c.ImageCropMode = "google/embeddinggemma-2", true, "quads_70"
	c.ImageMaxEdge, c.BatchSize, c.BatchWaitMS, c.MaxConcurrentRequests = defaultImageMaxEdge, 1, 5, 8
	c.BodyTokens, c.MaxTokens, c.RebalanceTail = 32, 64, false
	ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	req := ingestRequest(c, strings.Repeat("The landscape has a lake. ", 4), true)
	sum := sha256.Sum256(raw)
	req.BlobParts = []quivrplugin.IngestBlobPart{{
		Key: "photo", Role: "image", MediaType: "image/jpeg", SizeBytes: int64(len(raw)),
		SHA256: hex.EncodeToString(sum[:]), Reference: quivrplugin.BlobReference{Kind: "file", URL: "file://" + path},
	}}
	var samples []time.Duration
	for b.Loop() {
		req.OrganizationID = fmt.Sprint(len(samples))
		start := time.Now()
		segments, err := ing.SegmentAndEmbed(b.Context(), req)
		samples = append(samples, time.Since(start))
		if err != nil || len(segments) != 9 {
			b.Fatalf("SegmentAndEmbed: %d segments, want 9: %v", len(segments), err)
		}
	}
	reportLatency(b, samples)
}

// Use the repository's prepared EmbeddingGemma 2 tokenizer and real Rust
// runtime. The standard IPC benchmarks use a synthetic Python tokenizer.
func BenchmarkEmbeddingGemma2TokenizerBatch(b *testing.B) {
	model := os.Getenv("QUIVR_BENCH_TOKENIZER")
	python := os.Getenv("QUIVR_BENCH_PYTHON")
	if model == "" || python == "" {
		b.Skip("set QUIVR_BENCH_TOKENIZER and QUIVR_BENCH_PYTHON to the prepared EmbeddingGemma 2 tokenizer and runtime")
	}
	inputs := make([]tokenInput, 32)
	for n := range inputs {
		inputs[n] = tokenInput{
			Text:      fmt.Sprintf("Document %02d: %s", n, strings.Repeat("Indexing text, 日本語 and café. ", 30)),
			Special:   n%2 == 0,
			NoOffsets: n%4 == 1,
		}
	}
	tok := newLocalTokenizer(tokenizerConfiguration{
		Python: python, Model: model, SHA256: "4d777ef5bdc1aa36227abdfb77c3e49e7b9c892d16e1b6bda41c393504828be4",
	}, 1, slog.New(slog.DiscardHandler))
	b.Cleanup(tok.Close)
	<-tok.ready
	ctx := context.Background()
	if _, err := encodeBatch(ctx, tok, inputs); err != nil {
		b.Fatal(err)
	}
	var samples []time.Duration
	for b.Loop() {
		start := time.Now()
		out, err := encodeBatch(ctx, tok, inputs)
		samples = append(samples, time.Since(start))
		if err != nil || len(out) != len(inputs) {
			b.Fatalf("encodeBatch: %d rows, want %d: %v", len(out), len(inputs), err)
		}
	}
	reportLatency(b, samples)
}
