package quivrplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkServeSubscription drives a full subscription batch through the
// handler: request decoding, declared expression/configuration schemas for
// every evaluation, the plugin call and the response checks.
func BenchmarkServeSubscription(b *testing.B) {
	p, err := New(filepath.Join(fixtures, "manifests/valid/subscription.yaml"))
	if err != nil {
		b.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(fixtures, "requests/subscription/valid.json"))
	if err != nil {
		b.Fatal(err)
	}
	var request map[string]any
	if err := json.Unmarshal(raw, &request); err != nil {
		b.Fatal(err)
	}
	template := request["evaluations"].([]any)[0].(map[string]any)
	evaluations := make([]any, 0, p.m.Subscription.MaxBatchSize)
	for n := range cap(evaluations) {
		e := map[string]any{}
		for k, v := range template {
			e[k] = v
		}
		e["id"] = "e" + strings.Repeat("x", n%7) + string(rune('a'+n%26)) + hex.EncodeToString([]byte{byte(n)})
		evaluations = append(evaluations, e)
	}
	request["evaluations"] = evaluations
	body, _ := json.Marshal(request)
	if err := p.Subscription(subscriptionFunc(func(r *SubscriptionRequest) (*SubscriptionResponse, error) {
		out := &SubscriptionResponse{Decisions: make([]Decision, 0, len(r.Evaluations))}
		for _, e := range r.Evaluations {
			d := Match(e.ID, "the body mentions a strike", "body")
			d.Evidence.Details = map[string]any{"offsets": []int{1, 2, 3}, "term": "strike"}
			out.Decisions = append(out.Decisions, d)
		}
		return out, nil
	})); err != nil {
		b.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		b.Fatal(err)
	}
	if status, _, got := call(h, "/v0/contributions/subscription", body); status != 200 {
		b.Fatalf("got %d: %s", status, got)
	}
	b.ReportAllocs()
	for b.Loop() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v0/contributions/subscription", bytes.NewReader(body)))
		if w.Code != 200 {
			b.Fatalf("got %d: %s", w.Code, w.Body)
		}
	}
}

// BenchmarkVerifyEngineToken verifies one engine token against a three-key
// rotation ring read from the environment, as every signed request does.
func BenchmarkVerifyEngineToken(b *testing.B) {
	now := time.Now().Unix()
	past, future := now-3600, now+3600
	b.Setenv(EnvSigningKeys, signingRing(b, "current",
		signingKey("retired", oldSigningSecret, nil, &past),
		signingKey("previous", oldSigningSecret, nil, &future),
		signingKey("current", currentSigningSecret, &past, nil)))
	body := []byte(`{"invocation_id":"inv-1"}`)
	const target = "/v0/contributions/subscription"
	token := engineToken(b, currentSigningSecret, "current", "example.plugin", "example.plugin", http.MethodPost, target, body, now, now+30)
	b.ReportAllocs()
	for b.Loop() {
		if !verifyEngineToken(token, "example.plugin", http.MethodPost, target, body, now) {
			b.Fatal("token refused")
		}
	}
}

// BenchmarkReadIngestionLarge decodes a 4 MiB segment-and-embed request,
// where every pass over the body is visible.
func BenchmarkReadIngestionLarge(b *testing.B) {
	p, err := New(filepath.Join(fixtures, "manifests/valid/ingestion.yaml"))
	if err != nil {
		b.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(fixtures, "requests/ingestion/segment-and-embed-body-only.json"))
	if err != nil {
		b.Fatal(err)
	}
	var request map[string]any
	if err := json.Unmarshal(raw, &request); err != nil {
		b.Fatal(err)
	}
	parts := request["parts"].([]any)
	parts[0].(map[string]any)["text"] = strings.Repeat("word ", 4<<20/5)
	body, _ := json.Marshal(request)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v0/contributions/ingestion/segment_and_embed", bytes.NewReader(body))
		var into IngestRequest
		if !p.readIngestion(w, r, "plugins/v0/ingestion-segment-and-embed-request.schema.json", &into) {
			b.Fatalf("refused: %s", w.Body.String())
		}
	}
}

// BenchmarkNormalizerReadInputParallel reads a signed-URL input from 64
// goroutines and reports how many TCP connections the reads opened.
func BenchmarkNormalizerReadInputParallel(b *testing.B) {
	data := bytes.Repeat([]byte{0xcd}, 64<<10)
	sum := sha256.Sum256(data)
	var conns atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(data)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	req := &NormalizerRequest{Input: NormalizerInput{SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}}
	req.Input.Reference.Kind = "signed_url"
	req.Input.Reference.URL = server.URL + "/input"
	b.SetParallelism(max(1, 64/runtime.GOMAXPROCS(0)))
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := req.ReadInput(context.Background()); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(conns.Load()), "conns")
	b.ReportMetric(float64(conns.Load())/float64(b.N), "conns/op")
}
