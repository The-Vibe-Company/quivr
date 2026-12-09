package plugin

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
	"github.com/The-Vibe-Company/quivr/tests/fakes/process"
)

var now = time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

const cfgJSON = `{"tenant_id":"00000000-0000-0000-0000-000000000000","mailbox":"monitoring@example.org","backfill_since":"2026-09-28T09:00:00Z"}`
const secretJSON = `{"client_id":"11111111-1111-1111-1111-111111111111","client_secret":"test-secret-not-real"}`

// request decodes a protocol request the way the SDK does, so the
// credential is a quivrplugin.Credential.
func request(t *testing.T, into any, g *fakeGraph, config, credential string, checkpoint json.RawMessage, extra map[string]any) {
	t.Helper()
	if checkpoint == nil {
		checkpoint = json.RawMessage("null")
	}
	body := map[string]any{"invocation_id": "inv", "contribution": "connector", "organization_id": "org_a", "configuration": g.configuration(),
		"connector":  map[string]any{"instance_id": "connector_1", "kind": Kind, "config": json.RawMessage(config)},
		"credential": json.RawMessage(credential), "checkpoint": checkpoint, "now": now.Format(time.RFC3339), "page_in_run": 0, "reads_today": 0}
	for k, v := range extra {
		body[k] = v
	}
	raw, _ := json.Marshal(body)
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatal(err)
	}
}

func fetchWith(t *testing.T, g *fakeGraph, c *Mail, config, credential string, checkpoint json.RawMessage) (*quivrplugin.Page, error) {
	t.Helper()
	var r quivrplugin.FetchRequest
	request(t, &r, g, config, credential, checkpoint, nil)
	return c.Fetch(context.Background(), &r)
}

func fetch(t *testing.T, g *fakeGraph, c *Mail, checkpoint json.RawMessage) (*quivrplugin.Page, error) {
	t.Helper()
	return fetchWith(t, g, c, cfgJSON, secretJSON, checkpoint)
}

func checkpointOf(t *testing.T, p *quivrplugin.Page) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(p.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func typed(t *testing.T, err error) *quivrplugin.Error {
	t.Helper()
	var e *quivrplugin.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v is not a classified plugin error", err)
	}
	return e
}

// The kind's schemas and defaults are the manifest's; the plugin serves them.
func TestTheManifestDeclaresTheKindAndItsAttachments(t *testing.T) {
	p, err := quivrplugin.New("../quivr-plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := p.Manifest()
	kind := m.Connector.Kinds[Kind]
	if m.ID != "connector.m365_mail" || kind.DefaultIntervalSeconds != 60 || m.Connector.Attachments == nil || m.Connector.Attachments.MaxBytes != MaxAttachmentBytes {
		t.Fatalf("manifest %+v", m)
	}
	if _, err := p.MustConnector(Kind, New(nil)).Handler(); err != nil {
		t.Fatal(err)
	}
}

// Collection starts at most 7 days back: a first poll with an older
// backfill_since is refused as a configuration error, and nothing is read.
func TestABackfillOlderThanSevenDaysIsRefusedAtTheFirstPoll(t *testing.T) {
	g := newFakeGraph(t)
	old := `{"tenant_id":"t","mailbox":"m","backfill_since":"2026-09-20T00:00:00Z"}`
	_, err := fetchWith(t, g, g.connector(), old, secretJSON, nil)
	if e := typed(t, err); e.Class != quivrplugin.ClassSource || e.Code != "invalid_config" || g.observations().Tokens != 0 {
		t.Fatalf("%+v (tokens %d)", e, g.observations().Tokens)
	}
	// A later poll keeps collecting from its checkpoint.
	if _, err := fetchWith(t, g, g.connector(), old, secretJSON, json.RawMessage(`{"since":"2026-09-20T00:00:00Z"}`)); err != nil {
		t.Fatalf("an aged window must not stop a running instance: %v", err)
	}
	if _, err := fetchWith(t, g, g.connector(), `{"tenant_id":"t","mailbox":"m"}`, secretJSON, nil); err != nil {
		t.Fatalf("backfill is optional: %v", err)
	}
}

func TestAccessFailuresAreTypedAccessErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		fragment string
		f        failure
		tokenErr string
		code     string
	}{
		"mailbox outside the access scope": {fragment: "/messages/delta", f: failure{status: 403, code: "ErrorAccessDenied"}, code: "mailbox_access_denied"},
		"unknown folder":                   {fragment: "/messages/delta", f: failure{status: 404, code: "ErrorItemNotFound"}, code: "folder_not_found"},
		"expired secret":                   {tokenErr: "7000222", code: "secret_expired"},
		"wrong secret":                     {tokenErr: "7000215", code: "invalid_client_credential"},
		"unknown application":              {tokenErr: "700016", code: "app_not_found"},
		"unknown tenant":                   {tokenErr: "90002", code: "tenant_not_found"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGraph(t)
			g.app(map[string]any{"secret": "test-secret-not-real", "token_error": tc.tokenErr})
			if tc.fragment != "" {
				g.failNext(tc.fragment, tc.f)
			}
			_, err := fetch(t, g, g.connector(), nil)
			if e := typed(t, err); e.Class != quivrplugin.ClassAccess || e.Code != tc.code {
				t.Fatalf("got %+v want access/%s", e, tc.code)
			}
		})
	}
}

func TestThrottlingHonoursRetryAfter(t *testing.T) {
	g := newFakeGraph(t)
	g.addMessage("m1", "2026-09-28T10:00:00Z")
	c := g.connector()
	var slept []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	g.failNext("/messages/delta", failure{status: 429, code: "TooManyRequests", retryAfter: "3"})
	page, err := fetch(t, g, c, nil)
	if err != nil || len(page.Items) != 1 || len(slept) != 1 || slept[0] != 3*time.Second {
		t.Fatalf("items %v err %v slept %v", page, err, slept)
	}
	// A long Retry-After ends the run and carries the delay to the scheduler.
	g.failNext("/messages/delta", failure{status: 429, retryAfter: "120"})
	_, err = fetch(t, g, c, nil)
	if e := typed(t, err); e.Class != quivrplugin.ClassTransient || e.Code != "throttled" || e.RetryAfter != 120*time.Second {
		t.Fatalf("%+v", e)
	}
	g.failNext("/messages/delta", failure{status: 503}, failure{status: 503}, failure{status: 503})
	_, err = fetch(t, g, c, nil)
	if e := typed(t, err); e.Class != quivrplugin.ClassTransient || e.Code != "source_unavailable" {
		t.Fatalf("%+v", e)
	}
}

func TestAnAccessTokenIsCachedRenewedOnceAndPerSecret(t *testing.T) {
	g := newFakeGraph(t)
	g.addMessage("m1", "2026-09-28T10:00:00Z")
	c := g.connector()
	if _, err := fetch(t, g, c, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch(t, g, c, nil); err != nil || g.observations().Tokens != 1 {
		t.Fatalf("err %v tokens %d; the token must be cached", err, g.observations().Tokens)
	}
	g.failNext("/messages/delta", failure{status: 401, code: "InvalidAuthenticationToken"})
	if _, err := fetch(t, g, c, nil); err != nil || g.observations().Tokens != 2 {
		t.Fatalf("err %v tokens %d; a refused token is renewed once", err, g.observations().Tokens)
	}
	g.app(map[string]any{"secret": "rotated-secret-not-real"})
	if _, err := fetchWith(t, g, c, cfgJSON, `{"client_id":"11111111-1111-1111-1111-111111111111","client_secret":"rotated-secret-not-real"}`, nil); err != nil || g.observations().Tokens != 3 {
		t.Fatalf("err %v tokens %d; a rotated secret gets its own token", err, g.observations().Tokens)
	}
}

func TestCheckCredentialAsksForAToken(t *testing.T) {
	g := newFakeGraph(t)
	c := g.connector()
	var r quivrplugin.CredentialRequest
	request(t, &r, g, cfgJSON, secretJSON, nil, nil)
	if _, err := c.CheckCredential(context.Background(), &r); err != nil || g.observations().Tokens != 1 {
		t.Fatalf("err %v tokens %d", err, g.observations().Tokens)
	}
	g.app(map[string]any{"token_error": "7000222"})
	c = g.connector()
	if _, err := c.CheckCredential(context.Background(), &r); typed(t, err).Code != "secret_expired" {
		t.Fatalf("%v", err)
	}
}

func TestCertificateCredentialSignsAVerifiableAssertion(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "quivr-test"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	cred, _ := json.Marshal(map[string]string{"client_id": "11111111-1111-1111-1111-111111111111",
		"certificate_pem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		"private_key_pem": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))})
	g := newFakeGraph(t)
	g.app(map[string]any{"certificate": true})
	if _, err := fetchWith(t, g, g.connector(), cfgJSON, string(cred), nil); err != nil {
		t.Fatal(err)
	}
	form := g.observations().Form
	if form.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" || form.Get("client_secret") != "" {
		t.Fatalf("form %v", form)
	}
	parts := strings.Split(form.Get("client_assertion"), ".")
	if len(parts) != 3 {
		t.Fatal("assertion is not a JWT")
	}
	var header, claims map[string]any
	h, _ := base64.RawURLEncoding.DecodeString(parts[0])
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	_ = json.Unmarshal(h, &header)
	_ = json.Unmarshal(c, &claims)
	thumb := sha256.Sum256(der)
	if header["alg"] != "PS256" || header["x5t#S256"] != base64.RawURLEncoding.EncodeToString(thumb[:]) {
		t.Fatalf("header %v", header)
	}
	if claims["iss"] != "11111111-1111-1111-1111-111111111111" || claims["sub"] != claims["iss"] || !strings.HasSuffix(claims["aud"].(string), "/00000000-0000-0000-0000-000000000000/oauth2/v2.0/token") || claims["jti"] == "" {
		t.Fatalf("claims %v", claims)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPSS(&key.PublicKey, crypto.SHA256, digest[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}); err != nil {
		t.Fatalf("assertion signature: %v", err)
	}
}

func TestErrorsNeverCarryTheSecretOrToken(t *testing.T) {
	g := newFakeGraph(t)
	g.app(map[string]any{"token_error": "7000222"})
	_, err := fetch(t, g, g.connector(), nil)
	if strings.Contains(err.Error(), "test-secret") || strings.Contains(err.Error(), "token-") {
		t.Fatalf("error leaks a secret: %v", err)
	}
}

// The bearer token only goes to the configured Graph endpoint: a stored
// checkpoint link or an attachment listing's next page on another host is
// never followed, and collection carries on within Graph.
func TestLinksOutsideTheGraphEndpointAreNeverFollowed(t *testing.T) {
	var mu sync.Mutex
	var foreign []string
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		foreign = append(foreign, r.URL.String()+" with "+r.Header.Get("Authorization"))
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}, "@odata.deltaLink": "http://" + r.Host + "/v1.0/done"})
	}))
	t.Cleanup(elsewhere.Close)
	g := newFakeGraph(t)
	g.addMessage("m1", "2026-09-28T10:00:00Z", fileAttachment("a1", "r.pdf", "application/pdf", "%PDF", 0))
	g.control("mailbox", map[string]any{"attachments_next": elsewhere.URL + "/v1.0/users/monitoring@example.org/messages/m1/attachments?$skiptoken=1"})
	stored := json.RawMessage(`{"since":"2026-09-28T09:00:00Z","link":"` + elsewhere.URL + `/v1.0/users/monitoring@example.org/mailFolders/inbox/messages/delta?$deltatoken=0"}`)
	page, err := fetch(t, g, g.connector(), stored)
	mu.Lock()
	defer mu.Unlock()
	if len(foreign) != 0 {
		t.Fatalf("requests sent to another host: %v", foreign)
	}
	if err != nil || len(page.Items) != 1 || len(page.Items[0].Attachments) != 2 {
		t.Fatalf("collection within Graph: page %+v err %v", page, err)
	}
}

// An attachment's bytes come from its ref: the raw attachment or the HTML
// body; an attachment removed at the source is a source error.
func TestAttachmentRefsReadTheirBytes(t *testing.T) {
	g := newFakeGraph(t)
	g.addMessage("m1", "2026-09-28T10:00:00Z", fileAttachment("a1", "r.pdf", "application/pdf", "%PDF bytes", 0))
	c := g.connector()
	page, err := fetch(t, g, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	item := page.Items[0]
	for _, at := range item.Attachments {
		var r quivrplugin.AttachmentRequest
		request(t, &r, g, cfgJSON, secretJSON, nil, map[string]any{"item": map[string]any{"record_key": item.RecordKey}, "attachment": at})
		rc, err := c.OpenAttachment(context.Background(), &r)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		if at.Key == "attachment-01" && string(b) != "%PDF bytes" || at.Key == "original_body" && (int64(len(b)) != *at.SizeBytes || hash(b) != at.SHA256) {
			t.Fatalf("%s read %q", at.Key, b)
		}
	}
	g.control("delete-attachment", map[string]any{"id": "a1", "fields": map[string]any{"message_id": "m1"}})
	var r quivrplugin.AttachmentRequest
	request(t, &r, g, cfgJSON, secretJSON, nil, map[string]any{"item": map[string]any{"record_key": item.RecordKey}, "attachment": item.Attachments[1]})
	if _, err := c.OpenAttachment(context.Background(), &r); typed(t, err).Code != "attachment_gone" {
		t.Fatalf("%v", err)
	}
}

// An attachment larger than announced is recorded in the mail's
// attachments_skipped with its name, as the connector did before streaming.
func TestASkippedAttachmentIsRecordedInTheMailHeaders(t *testing.T) {
	g := newFakeGraph(t)
	g.addMessage("m1", "2026-09-28T10:00:00Z", fileAttachment("a1", "r.pdf", "application/pdf", "%PDF", 0))
	c := g.connector()
	page, err := fetch(t, g, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	item := page.Items[0]
	var r quivrplugin.AttachmentRequest
	request(t, &r, g, cfgJSON, secretJSON, nil, map[string]any{"item": map[string]any{"record_key": item.RecordKey, "extensions": item.Extensions}, "attachment": item.Attachments[1]})
	exts, err := c.SkippedAttachment(context.Background(), &r, quivrplugin.SkipTooLarge)
	if err != nil {
		t.Fatal(err)
	}
	skipped := exts[MailExtension].Data["attachments_skipped"].([]any)
	if len(skipped) != 1 || skipped[0].(map[string]any)["name"] != "r.pdf" || skipped[0].(map[string]any)["reason"] != "too_large" || skipped[0].(map[string]any)["size"] != int64(4) {
		t.Fatalf("skipped %v", skipped)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// hydration reports a per-message read (re-read or attachment listing), as
// opposed to the delta page or token requests.
func hydration(r *http.Request) (string, bool) {
	_, rest, ok := strings.Cut(r.URL.Path, "/messages/")
	if !ok || rest == "delta" {
		return "", false
	}
	id, _, _ := strings.Cut(rest, "/")
	return id, true
}

// hydrationPage seeds one full delta page of messages that each need an
// attachment listing, m01 being the oldest.
func hydrationPage(g *fakeGraph) {
	g.control("mailbox", map[string]any{"page_size": pageSize})
	for n := 1; n <= pageSize; n++ {
		id := fmt.Sprintf("m%02d", n)
		g.addMessage(id, fmt.Sprintf("2026-09-28T10:%02d:00Z", n), fileAttachment("a"+id, id+".pdf", "application/pdf", "%PDF "+id, 0))
	}
}

// connectorVia returns a connector whose requests go through rt.
func connectorVia(hydrate int, rt roundTripFunc) *Mail {
	c := New(&http.Client{Timeout: 5 * time.Second, Transport: rt})
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	c.hydrate = hydrate
	return c
}

func graphIDs(p *quivrplugin.Page) []string {
	var ids []string
	for _, it := range p.Items {
		ids = append(ids, it.Extensions[MailExtension].Data["graph_id"].(string))
	}
	return ids
}

// Hydration reads run in parallel, bounded, and the page keeps the delta
// order even when later messages answer first.
func TestHydrationIsParallelBoundedAndKeepsThePageOrder(t *testing.T) {
	g := newFakeGraph(t)
	hydrationPage(g)
	sequential, err := fetch(t, g, func() *Mail { c := g.connector(); c.hydrate = 1; return c }(), nil)
	if err != nil || len(sequential.Items) != pageSize {
		t.Fatalf("sequential page %v err %v", sequential, err)
	}
	var inFlight, peak atomic.Int32
	c := connectorVia(hydrateConcurrency, func(r *http.Request) (*http.Response, error) {
		if id, ok := hydration(r); ok {
			n := inFlight.Add(1)
			defer inFlight.Add(-1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			// Later messages answer first.
			var k int
			_, _ = fmt.Sscanf(id, "m%d", &k)
			time.Sleep(time.Duration(pageSize-k+1) * 3 * time.Millisecond)
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	parallel, err := fetch(t, g, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p := peak.Load(); p < 2 || p > hydrateConcurrency {
		t.Fatalf("peak hydration reads in flight %d, want 2..%d", p, hydrateConcurrency)
	}
	if !reflect.DeepEqual(graphIDs(parallel), graphIDs(sequential)) || !reflect.DeepEqual(parallel.Items, sequential.Items) {
		t.Fatalf("parallel page %v differs from sequential %v", graphIDs(parallel), graphIDs(sequential))
	}
	if !reflect.DeepEqual(checkpointOf(t, parallel), checkpointOf(t, sequential)) || parallel.More != sequential.More {
		t.Fatalf("checkpoint %s more %v, want %s more %v", checkpointOf(t, parallel), parallel.More, checkpointOf(t, sequential), sequential.More)
	}
}

// A message gone between listing and reading is skipped; its neighbours keep
// their order.
func TestAGoneMessageIsSkippedWithoutReorderingThePage(t *testing.T) {
	g := newFakeGraph(t)
	hydrationPage(g)
	g.failNext("/messages/m03/attachments", failure{status: 404, code: "ErrorItemNotFound"})
	g.failNext("/messages/m08/attachments", failure{status: 404, code: "ErrorItemNotFound"})
	page, err := fetch(t, g, g.connector(), nil)
	want := []string{"m01", "m02", "m04", "m05", "m06", "m07", "m09", "m10"}
	if err != nil || !reflect.DeepEqual(graphIDs(page), want) {
		t.Fatalf("ids %v err %v, want %v", graphIDs(page), err, want)
	}
}

// A throttled hydration read ends the page with its Retry-After, as a
// throttled delta read does.
func TestAThrottledHydrationEndsThePageWithItsRetryAfter(t *testing.T) {
	g := newFakeGraph(t)
	hydrationPage(g)
	g.failNext("/messages/m05/attachments", failure{status: 429, code: "TooManyRequests", retryAfter: "120"})
	page, err := fetch(t, g, g.connector(), nil)
	if e := typed(t, err); page != nil || e.Class != quivrplugin.ClassTransient || e.Code != "throttled" || e.RetryAfter != 120*time.Second {
		t.Fatalf("page %v err %+v", page, e)
	}
}

// The first failing read cancels the reads still in flight; the call returns
// that error only after every worker has stopped.
func TestTheFirstHydrationErrorCancelsTheOthersWithoutLeaks(t *testing.T) {
	g := newFakeGraph(t)
	hydrationPage(g)
	g.failNext("/messages/m04/attachments", failure{status: 403, code: "ErrorAccessDenied"})
	var active, started atomic.Int32
	c := connectorVia(hydrateConcurrency, func(r *http.Request) (*http.Response, error) {
		id, ok := hydration(r)
		if !ok || id == "m04" {
			return http.DefaultTransport.RoundTrip(r)
		}
		active.Add(1)
		started.Add(1)
		defer active.Add(-1)
		<-r.Context().Done() // the other reads hang until cancelled
		return nil, r.Context().Err()
	})
	done := make(chan error, 1)
	go func() { _, err := fetch(t, g, c, nil); done <- err }()
	select {
	case err := <-done:
		if e := typed(t, err); e.Class != quivrplugin.ClassAccess || e.Code != "mailbox_access_denied" {
			t.Fatalf("got %+v, want the first error", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first error did not cancel the reads in flight")
	}
	if a, s := active.Load(), started.Load(); a != 0 || s >= pageSize-1 {
		t.Fatalf("%d reads still running, %d started after the failure", a, s)
	}
}

// A cancelled run stops every read and returns no partial page.
func TestACancelledRunStopsEveryReadAndReturnsNoPage(t *testing.T) {
	g := newFakeGraph(t)
	hydrationPage(g)
	var active atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := connectorVia(hydrateConcurrency, func(r *http.Request) (*http.Response, error) {
		if _, ok := hydration(r); !ok {
			return http.DefaultTransport.RoundTrip(r)
		}
		if active.Add(1) == hydrateConcurrency {
			cancel() // every worker is busy: the caller gives up
		}
		defer active.Add(-1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	var r quivrplugin.FetchRequest
	request(t, &r, g, cfgJSON, secretJSON, nil, nil)
	page, err := c.Fetch(ctx, &r)
	if e := typed(t, err); page != nil || e.Class != quivrplugin.ClassTransient {
		t.Fatalf("page %v err %+v", page, e)
	}
	if a := active.Load(); a != 0 {
		t.Fatalf("%d reads outlived the call", a)
	}
}

// Concurrent reads refused with 401 each renew the shared token, race-free.
// A renewal is not coalesced across workers (auth.go): a read missing the
// cache during another's renewal issues its own token, so the count is bounded
// by the workers rather than exact.
func TestConcurrentlyRefusedTokensAreRenewed(t *testing.T) {
	g := newFakeGraph(t)
	hydrationPage(g)
	for _, id := range []string{"m02", "m05", "m09"} {
		g.failNext("/messages/"+id+"/attachments", failure{status: 401, code: "InvalidAuthenticationToken"})
	}
	page, err := fetch(t, g, g.connector(), nil)
	if tokens := g.observations().Tokens; err != nil || len(page.Items) != pageSize || tokens < 2 || tokens > 1+3*hydrateConcurrency {
		t.Fatalf("items %d err %v tokens %d", len(page.Items), err, tokens)
	}
}

// The default client pools connections for parallel hydration without
// altering the process-wide transport.
func TestTheDefaultClientPoolsConnectionsPerHost(t *testing.T) {
	tr, ok := New(nil).client.Transport.(*http.Transport)
	if !ok || tr == http.DefaultTransport || tr.MaxIdleConnsPerHost != maxIdleConnsPerHost || tr.Proxy == nil {
		t.Fatalf("transport %#v", tr)
	}
	if http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost == maxIdleConnsPerHost {
		t.Fatal("the shared default transport was modified")
	}
}

// BenchmarkFetchHydration reads one full delta page (10 messages, each with
// an attachment listing) through a TLS proxy adding a Graph-like round trip.
// "before" is the sequential read over net/http's default pool; "after" is
// the bounded parallel read over the pooled transport.
func BenchmarkFetchHydration(b *testing.B) {
	const rtt = 5 * time.Millisecond
	graph := process.Start(b, "graph").URL
	target, _ := url.Parse(graph)
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/_fake/") {
			time.Sleep(rtt)
		}
		proxy.ServeHTTP(w, r)
	}))
	b.Cleanup(front.Close)
	control := func(path string, body map[string]any) {
		body["mailbox"] = "monitoring@example.org"
		raw, _ := json.Marshal(body)
		resp, err := http.Post(graph+"/_fake/"+path, "application/json", strings.NewReader(string(raw)))
		if err != nil || resp.StatusCode != 200 {
			b.Fatalf("control %s: %v", path, err)
		}
		resp.Body.Close()
	}
	control("apps", map[string]any{"client_id": "11111111-1111-1111-1111-111111111111", "secret": "test-secret-not-real"})
	control("mailbox", map[string]any{"page_size": pageSize})
	for n := 1; n <= pageSize; n++ {
		id := fmt.Sprintf("m%02d", n)
		at := fileAttachment("a"+id, id+".pdf", "application/pdf", "%PDF "+id, 0)
		control("messages", map[string]any{"message": map[string]any{"id": id, "internetMessageId": "<" + id + "@example.org>", "subject": id,
			"body": map[string]any{"contentType": "text", "content": id}, "receivedDateTime": fmt.Sprintf("2026-09-28T10:%02d:00Z", n), "hasAttachments": true},
			"attachments": []any{map[string]any{"meta": at.meta, "data_b64": base64.StdEncoding.EncodeToString([]byte(at.bytes))}}})
	}
	raw, _ := json.Marshal(map[string]any{"invocation_id": "inv", "contribution": "connector", "organization_id": "org_a",
		"configuration": map[string]any{"login_endpoint": front.URL, "graph_endpoint": front.URL + "/v1.0"},
		"connector":     map[string]any{"instance_id": "connector_1", "kind": Kind, "config": json.RawMessage(cfgJSON)},
		"credential":    json.RawMessage(secretJSON), "checkpoint": nil, "now": now.Format(time.RFC3339), "page_in_run": 0, "reads_today": 0})
	var req quivrplugin.FetchRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		b.Fatal(err)
	}
	base := front.Client().Transport.(*http.Transport)
	for _, bc := range []struct {
		name      string
		hydrate   int
		transport *http.Transport
	}{
		{"before", 1, base.Clone()},
		{"after", hydrateConcurrency, pooledTransport(base)},
	} {
		b.Run(bc.name, func(b *testing.B) {
			c := New(&http.Client{Timeout: 30 * time.Second, Transport: bc.transport})
			c.hydrate = bc.hydrate
			b.Cleanup(bc.transport.CloseIdleConnections)
			for b.Loop() {
				page, err := c.Fetch(context.Background(), &req)
				if err != nil || len(page.Items) != pageSize {
					b.Fatalf("page %v err %v", page, err)
				}
			}
		})
	}
}
