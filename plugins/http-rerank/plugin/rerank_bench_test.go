package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type staticTransport struct {
	body   []byte
	status int
}

func (t staticTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, err := io.Copy(io.Discard, req.Body); err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode:    t.status,
		Status:        fmt.Sprintf("%d %s", t.status, http.StatusText(t.status)),
		Header:        make(http.Header),
		Body:          io.NopCloser(bytes.NewReader(t.body)),
		ContentLength: int64(len(t.body)),
		Request:       req,
	}, nil
}

func benchmarkDocs(count int) []string {
	docs := make([]string, count)
	for i := range docs {
		docs[i] = fmt.Sprintf("passage %d %s", i, strings.Repeat("relevant body text ", 20))
	}
	return docs
}

func teiResponse(count int) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i := range count {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, `{"index":%d,"score":0.%06d}`, i, 999999-i)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

func cohereResponse(count int) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"results":[`)
	for i := range count {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, `{"index":%d,"relevance_score":0.%06d}`, i, 999999-i)
	}
	buf.WriteString(`]}`)
	return buf.Bytes()
}

func benchmarkRerank(b *testing.B, cfg configuration, response []byte) {
	b.Helper()
	r := retriever{
		client:  &http.Client{Transport: staticTransport{body: response, status: http.StatusOK}},
		stats:   &diagnostics{},
		cache:   &pairCache{capacity: 64},
		flights: &pairFlights{},
	}
	docs := benchmarkDocs(profileLimit)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := r.rerank(context.Background(), cfg, "search phrase", docs); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRerankTEI(b *testing.B) {
	benchmarkRerank(b, configuration{Endpoint: "https://rerank.example/rerank", Protocol: "tei", TimeoutMS: 10000}, teiResponse(profileLimit))
}

func BenchmarkRerankCohere(b *testing.B) {
	benchmarkRerank(b, configuration{Endpoint: "https://rerank.example/rerank", Protocol: "cohere", Model: "example-model", TimeoutMS: 10000}, cohereResponse(profileLimit))
}

func BenchmarkDecodeScoresTEI(b *testing.B) {
	raw := teiResponse(profileLimit)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeScores(raw, "tei", profileLimit); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeScoresCohere(b *testing.B) {
	raw := cohereResponse(profileLimit)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := decodeScores(raw, "cohere", profileLimit); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeScoresLegacyTEI(b *testing.B) {
	raw := teiResponse(profileLimit)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := legacyDecodeScores(raw, "tei", profileLimit); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeScoresLegacyCohere(b *testing.B) {
	raw := cohereResponse(profileLimit)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := legacyDecodeScores(raw, "cohere", profileLimit); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMarshalTEI(b *testing.B) {
	payload := struct {
		Query    string   `json:"query"`
		Texts    []string `json:"texts"`
		Truncate bool     `json:"truncate"`
	}{"search phrase", benchmarkDocs(profileLimit), true}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := json.Marshal(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMarshalCohere(b *testing.B) {
	payload := struct {
		Model     string   `json:"model"`
		Query     string   `json:"query"`
		Documents []string `json:"documents"`
		TopN      int      `json:"top_n"`
	}{"example-model", "search phrase", benchmarkDocs(profileLimit), profileLimit}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := json.Marshal(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeTEI(b *testing.B) {
	docs := benchmarkDocs(profileLimit)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := encodePayload(struct {
			Query    string   `json:"query"`
			Texts    []string `json:"texts"`
			Truncate bool     `json:"truncate"`
		}{"search phrase", docs, true}, payloadCapacity("", "search phrase", docs)); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeCohere(b *testing.B) {
	docs := benchmarkDocs(profileLimit)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := encodePayload(struct {
			Model     string   `json:"model"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
			TopN      int      `json:"top_n"`
		}{"example-model", "search phrase", docs, profileLimit}, payloadCapacity("example-model", "search phrase", docs)); err != nil {
			b.Fatal(err)
		}
	}
}

func legacyRerank(ctx context.Context, r retriever, cfg configuration, query string, docs []string) ([]float64, string, error) {
	var payload any
	switch cfg.Protocol {
	case "tei":
		payload = struct {
			Query    string   `json:"query"`
			Texts    []string `json:"texts"`
			Truncate bool     `json:"truncate"`
		}{query, docs, true}
	case "cohere":
		payload = struct {
			Model     string   `json:"model"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
			TopN      int      `json:"top_n"`
		}{cfg.Model, query, docs, len(docs)}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, timeoutPhaseNone, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, timeoutPhaseNone, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		return nil, timeoutPhaseHTTPRoundTrip, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return nil, timeoutPhaseResponseRead, err
	}
	scores, err := legacyDecodeScores(raw, cfg.Protocol, len(docs))
	return scores, timeoutPhaseNone, err
}

func benchmarkLegacyRerank(b *testing.B, cfg configuration, response []byte) {
	b.Helper()
	r := retriever{
		client:  &http.Client{Transport: staticTransport{body: response, status: http.StatusOK}},
		stats:   &diagnostics{},
		cache:   &pairCache{capacity: 64},
		flights: &pairFlights{},
	}
	docs := benchmarkDocs(profileLimit)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := legacyRerank(context.Background(), r, cfg, "search phrase", docs); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRerankLegacyTEI(b *testing.B) {
	benchmarkLegacyRerank(b, configuration{Endpoint: "https://rerank.example/rerank", Protocol: "tei", TimeoutMS: 10000}, teiResponse(profileLimit))
}

func BenchmarkRerankLegacyCohere(b *testing.B) {
	benchmarkLegacyRerank(b, configuration{Endpoint: "https://rerank.example/rerank", Protocol: "cohere", Model: "example-model", TimeoutMS: 10000}, cohereResponse(profileLimit))
}
