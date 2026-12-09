package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

var (
	benchWindows  []Window
	benchSegments []quivrplugin.Segment
	benchErr      error
)

func benchParts() []Part {
	return []Part{
		{Key: "title", Role: "title", Text: strings.Repeat("harbour ", 200)},
		{Key: "body", Role: "body", Text: longBody(100)},
	}
}

// BenchmarkTokenWindowsProcess measures segmentation: boundary selection,
// window building, derivation hashes and the final model-input token count.
func BenchmarkTokenWindowsProcess(b *testing.B) {
	parts := benchParts()
	windows := TokenWindows{Tokenizer: wordTokenizer{}}
	ctx := context.Background()
	b.ReportAllocs()
	b.SetBytes(int64(len(parts[1].Text)))
	b.ResetTimer()
	for range b.N {
		benchWindows, benchErr = windows.Process(ctx, parts)
	}
	if benchErr != nil {
		b.Fatal(benchErr)
	}
}

// BenchmarkSegmentAndEmbedSegmentsOnly measures one ingest call without
// vectors: segmentation, single-pass hashing and provenance encoding.
func BenchmarkSegmentAndEmbedSegmentsOnly(b *testing.B) {
	parts := benchParts()
	c := configuration{Tokenizer: TokenizerConfig{Python: "unused", Model: "unused"}}
	raw, _ := json.Marshal(c)
	impl := &ingester{backends: map[string]*backend{string(raw): {windows: TokenWindows{Tokenizer: wordTokenizer{}}}}}
	req := &quivrplugin.IngestRequest{Configuration: raw}
	for _, p := range parts {
		req.Parts = append(req.Parts, quivrplugin.IngestPart{Key: p.Key, Role: p.Role, Text: p.Text})
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.SetBytes(int64(len(parts[1].Text)))
	b.ResetTimer()
	for range b.N {
		benchSegments, benchErr = impl.SegmentAndEmbed(ctx, req)
	}
	if benchErr != nil {
		b.Fatal(benchErr)
	}
}

const profileInfo = `{"version":"1.9.3","sha":"06670157fb6c1523482219bdb2d1660277d38088","model_dtype":"float32","max_input_length":512,"auto_truncate":false,"model_type":{"embedding":{"pooling":"mean"}}}`

type infoCounter struct{ requests atomic.Int64 }

func (c *infoCounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.requests.Add(1)
	_, _ = w.Write([]byte(profileInfo))
}

// BenchmarkVerifyProfile measures the profile check an ingest call makes. The
// info_rtt/op metric is the number of GET /info round trips per operation.
func BenchmarkVerifyProfile(b *testing.B) {
	counter := &infoCounter{}
	server := httptest.NewServer(counter)
	defer server.Close()
	encoder := Encoder{Endpoint: server.URL}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		benchErr = encoder.verifyProfile(ctx)
	}
	b.StopTimer()
	if benchErr != nil {
		b.Fatal(benchErr)
	}
	b.ReportMetric(float64(counter.requests.Load())/float64(b.N), "info_rtt/op")
}
