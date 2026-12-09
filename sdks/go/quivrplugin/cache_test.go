package quivrplugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The parsed ring is reused only while the environment value is unchanged: a
// rotated, broken or removed ring takes effect on the very next token.
func TestSigningRingCacheFollowsTheEnvironment(t *testing.T) {
	now := time.Now().Unix()
	body := []byte(`{}`)
	const target = "/v0/contributions/subscription"
	current := engineToken(t, currentSigningSecret, "current", "p", "p", http.MethodPost, target, body, now, now+30)
	old := engineToken(t, oldSigningSecret, "old", "p", "p", http.MethodPost, target, body, now, now+30)
	verify := func(token string) bool { return verifyEngineToken(token, "p", http.MethodPost, target, body, now) }

	t.Setenv(EnvSigningKeys, signingRing(t, "current", signingKey("current", currentSigningSecret, nil, nil)))
	if !verify(current) || !verify(current) || verify(old) {
		t.Fatal("initial ring")
	}
	t.Setenv(EnvSigningKeys, signingRing(t, "old", signingKey("old", oldSigningSecret, nil, nil)))
	if verify(current) || !verify(old) {
		t.Fatal("rotated ring was not picked up")
	}
	t.Setenv(EnvSigningKeys, `{"active":"old","keys":[]}`)
	if verify(old) || verify(old) {
		t.Fatal("an invalid ring must fail closed, also when cached")
	}
	t.Setenv(EnvSigningKeys, "")
	if verify(old) {
		t.Fatal("removed ring still verifies")
	}
	t.Setenv(EnvSigningKeys, signingRing(t, "old", signingKey("old", oldSigningSecret, nil, nil)))
	if !verify(old) {
		t.Fatal("repaired ring was not picked up")
	}
	// The time window is evaluated per token, not when the ring is parsed.
	future := now + 3600
	t.Setenv(EnvSigningKeys, signingRing(t, "old", signingKey("old", oldSigningSecret, &future, nil)))
	if verify(old) {
		t.Fatal("key used before not_before")
	}
	if verifyEngineToken(engineToken(t, oldSigningSecret, "old", "p", "p", http.MethodPost, target, body, future, future+30), "p", http.MethodPost, target, body, future) {
		return
	}
	t.Fatal("key refused after not_before")
}

func TestSigningRingCacheIsRaceFree(t *testing.T) {
	now := time.Now().Unix()
	t.Setenv(EnvSigningKeys, signingRing(t, "current", signingKey("current", currentSigningSecret, nil, nil)))
	token := engineToken(t, currentSigningSecret, "current", "p", "p", http.MethodGet, "/v0/discovery", nil, now, now+30)
	var wg sync.WaitGroup
	var refused atomic.Int64
	for range 16 {
		wg.Go(func() {
			for range 50 {
				if !verifyEngineToken(token, "p", http.MethodGet, "/v0/discovery", nil, now) {
					refused.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if refused.Load() != 0 {
		t.Fatalf("%d valid tokens refused", refused.Load())
	}
}

// The declared expression schema is compiled once and still refuses with the
// same code and message, concurrently.
func TestSubscriptionDeclaredSchemasAreCompiledOnce(t *testing.T) {
	p, err := New(filepath.Join(fixtures, "manifests/valid/subscription.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Subscription(subscriptionFunc(func(r *SubscriptionRequest) (*SubscriptionResponse, error) {
		out := &SubscriptionResponse{}
		for _, e := range r.Evaluations {
			out.Decisions = append(out.Decisions, NoMatch(e.ID))
		}
		return out, nil
	})); err != nil {
		t.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	valid, err := os.ReadFile(filepath.Join(fixtures, "requests/subscription/valid.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(valid, &doc); err != nil {
		t.Fatal(err)
	}
	doc["evaluations"].([]any)[0].(map[string]any)["expression"] = map[string]any{"kind": "substring", "text": ""}
	invalid, _ := json.Marshal(doc)
	compiled, err := compileDeclared(p.m.Subscription.ExpressionSchema)
	if err != nil {
		t.Fatal(err)
	}
	var expression struct {
		Evaluations []struct{ Expression json.RawMessage } `json:"evaluations"`
	}
	_ = json.Unmarshal(invalid, &expression)
	want := validateWith(compiled, expression.Evaluations[0].Expression).Error()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if status, _, got := call(h, "/v0/contributions/subscription", valid); status != 200 {
				t.Errorf("valid: %d %s", status, got)
			}
			status, out, got := call(h, "/v0/contributions/subscription", invalid)
			if status != 400 || out["code"] != "invalid_expression" || out["message"] != want {
				t.Errorf("invalid: %d %s, want message %q", status, got, want)
			}
		})
	}
	wg.Wait()
}

func TestSubscriptionEvidenceExplanationNUL(t *testing.T) {
	p, err := New(filepath.Join(fixtures, "manifests/valid/subscription.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Subscription(subscriptionFunc(func(r *SubscriptionRequest) (*SubscriptionResponse, error) {
		out := &SubscriptionResponse{}
		for _, e := range r.Evaluations {
			out.Decisions = append(out.Decisions, Match(e.ID, "bad\x00", "body"))
		}
		return out, nil
	})); err != nil {
		t.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(filepath.Join(fixtures, "requests/subscription/valid.json"))
	status, doc, got := call(h, "/v0/contributions/subscription", body)
	if status != 500 || doc["code"] != "invalid_response" || doc["message"] != "evidence: JSON contains NUL" {
		t.Fatalf("got %d: %s", status, got)
	}
}

// A configuration refusal still precedes a typed decode error, including for
// request types decoded through the generic path.
func TestReadIngestionConfigurationPrecedesDecodeErrors(t *testing.T) {
	p, err := New(filepath.Join(fixtures, "manifests/valid/ingestion.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	p.configSch, err = compileDeclared([]byte(`{"type":"object","required":["max_pages"]}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(fixtures, "requests/ingestion/segment-and-embed-body-only.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	read := func(config any, into any) (*httptest.ResponseRecorder, bool) {
		doc["configuration"] = config
		body, _ := json.Marshal(doc)
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v0/contributions/ingestion/segment_and_embed", strings.NewReader(string(body)))
		return w, p.readIngestion(w, r, "plugins/v0/ingestion-segment-and-embed-request.schema.json", into)
	}
	var typed IngestRequest
	if w, ok := read(map[string]any{"max_pages": 2}, &typed); !ok || string(typed.Configuration) != `{"max_pages":2}` {
		t.Fatalf("typed: %v %s", ok, w.Body)
	}
	if w, ok := read(map[string]any{}, &typed); ok || !strings.Contains(w.Body.String(), "invalid_configuration") {
		t.Fatalf("typed invalid configuration: %s", w.Body)
	}
	var mistyped struct {
		InvocationID int `json:"invocation_id"`
	}
	if w, ok := read(map[string]any{}, &mistyped); ok || !strings.Contains(w.Body.String(), "invalid_configuration") {
		t.Fatalf("configuration must be refused before the decode error: %s", w.Body)
	}
	if w, ok := read(map[string]any{"max_pages": 2}, &mistyped); ok || !strings.Contains(w.Body.String(), `"invalid_request"`) {
		t.Fatalf("decode error: %s", w.Body)
	}
}

// ReadInput refuses redirects instead of following them to another host.
func TestNormalizerReadInputRefusesRedirects(t *testing.T) {
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed.Store(true)
		_, _ = w.Write([]byte("internal"))
	}))
	defer target.Close()
	origin := httptest.NewServer(http.RedirectHandler(target.URL+"/metadata", http.StatusFound))
	defer origin.Close()
	sum := sha256.Sum256([]byte("internal"))
	req := &NormalizerRequest{Input: NormalizerInput{SizeBytes: 8, SHA256: hex.EncodeToString(sum[:])}}
	req.Input.Reference.Kind = "signed_url"
	req.Input.Reference.URL = origin.URL + "/input"
	_, err := req.ReadInput(context.Background())
	var ce *ContributionError
	if !errors.As(err, &ce) || ce.Code != "input_unavailable" || ce.Message != "input service refused the read" || ce.Retryable {
		t.Fatalf("got %#v", err)
	}
	if followed.Load() {
		t.Fatal("the redirect was followed")
	}
	if strings.Contains(err.Error(), origin.URL) {
		t.Fatal("error quotes the input URL")
	}
}
