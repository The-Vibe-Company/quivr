package quivrplugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pusher is a push kind's connector whose Receive answer each test chooses.
type pusher struct {
	fake
	receive func(*ReceiveRequest) (*Delivery, error)
}

func (p pusher) Receive(_ context.Context, r *ReceiveRequest) (*Delivery, error) { return p.receive(r) }

func newPushPlugin(t *testing.T, fetch func(*FetchRequest) (*Page, error), receive func(*ReceiveRequest) (*Delivery, error)) *Plugin {
	t.Helper()
	p, err := New("testdata/push.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p.MustConnector("alerts", pusher{fake{fetch}, receive})
	return p
}

func receiveBody(method, query string, headers map[string][]string, body []byte) []byte {
	raw, _ := json.Marshal(map[string]any{
		"invocation_id": "inv-1", "contribution": "connector", "organization_id": "org-1", "configuration": map[string]any{},
		"connector":  map[string]any{"instance_id": "c-1", "kind": "alerts", "corpus_id": "corpus-1", "source_namespace": "alerts", "config": map[string]any{}},
		"credential": map[string]any{"token": secret}, "checkpoint": nil, "now": "2026-09-29T09:00:00Z", "reads_today": 3,
		"request": map[string]any{"method": method, "query": query, "headers": headers, "body_base64": base64.StdEncoding.EncodeToString(body)},
	})
	return raw
}

const receiveRoute = "/v0/contributions/connector/receive"

func TestReceiveHandsTheExactDeliveryAndReturnsTheVerdict(t *testing.T) {
	body := []byte("{\"alert\": \"fog\"}\n\x00binary")
	var seen *ReceiveRequest
	p := newPushPlugin(t, nil, func(r *ReceiveRequest) (*Delivery, error) {
		seen = r
		if r.Request.Header("X-Signature") != "sig-1" {
			return Refuse(401, "bad signature"), nil
		}
		d := Accept(Item{RecordKey: "alert-1", Revision: "1", Content: Text("Fog")})
		d.Reads = 1
		return d, nil
	})
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	status, out, raw := call(h, receiveRoute, receiveBody("POST", "a=1", map[string][]string{"x-signature": {"sig-1"}}, body))
	if status != 200 || out["verdict"] != "accepted" || strings.Contains(raw, secret) {
		t.Fatalf("status %d: %s", status, raw)
	}
	if err := validate("plugins/v0/connector-receive-response.schema.json", []byte(raw)); err != nil {
		t.Fatal(err)
	}
	if string(seen.Request.Body()) != string(body) || seen.Request.QueryValues().Get("a") != "1" || seen.ReadsToday != 3 || seen.Connector.CorpusID != "corpus-1" {
		t.Fatalf("the plugin saw %+v body %q", seen.Request, seen.Request.Body())
	}
	status, out, raw = call(h, receiveRoute, receiveBody("POST", "", map[string][]string{"x-signature": {"forged"}}, body))
	if status != 200 || out["verdict"] != "refused" || out["response"].(map[string]any)["status"] != 401.0 || out["items"] != nil {
		t.Fatalf("status %d: %s", status, raw)
	}
}

func TestReceiveClassifiesErrorsAndRefusesIncoherentDeliveries(t *testing.T) {
	item := Item{RecordKey: "alert-1", Content: Text("Fog")}
	for name, tc := range map[string]struct {
		delivery *Delivery
		err      error
	}{
		"accepted with a 4xx": {delivery: &Delivery{Verdict: VerdictAccepted, Status: 400}},
		"refused with items":  {delivery: &Delivery{Verdict: VerdictRefused, Status: 401, Items: []Item{item}}},
		"refused with a 2xx":  {delivery: &Delivery{Verdict: VerdictRefused, Status: 200}},
		"too many items":      {delivery: Accept(item, item, item)},
		"attachments":         {delivery: Accept(Item{RecordKey: "a", Content: NewManifest(TextPart("b", "body", "x")), Attachments: []Attachment{{Key: "f", Role: "attachment", MediaType: "text/plain", Ref: "r"}}})},
		"empty manifest":      {delivery: Accept(Item{RecordKey: "a", Content: NewManifest()})},
		"no delivery":         {},
		"handler error":       {err: errors.New("source unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPushPlugin(t, nil, func(*ReceiveRequest) (*Delivery, error) { return tc.delivery, tc.err })
			h, _ := p.Handler()
			status, out, raw := call(h, receiveRoute, receiveBody("GET", "", map[string][]string{}, nil))
			wantStatus, wantCode, wantClass, retryable := 500, "invalid_response", "source", false
			if tc.err != nil {
				wantStatus, wantCode, wantClass, retryable = 503, "unexpected_error", "transient", true
			}
			if status != wantStatus || out["code"] != wantCode || out["error_class"] != wantClass || out["retryable"] != retryable {
				t.Fatalf("status %d: %s", status, raw)
			}
		})
	}
}

func TestPushKindsNeedReceiverAndPluginAPI05(t *testing.T) {
	p, err := New("testdata/push.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p.MustConnector("alerts", fake{})
	if _, err := p.Handler(); err == nil || !strings.Contains(err.Error(), "Receiver") {
		t.Fatalf("a push kind without Receiver was served: %v", err)
	}
	raw, _ := os.ReadFile("testdata/push.yaml")
	old := filepath.Join(t.TempDir(), "quivr-plugin.yaml")
	_ = os.WriteFile(old, []byte(strings.Replace(string(raw), `">=0.5.0 <0.6.0"`, `">=0.4.0 <0.5.0"`, 1)), 0o600)
	if _, err := New(old); err == nil || !strings.Contains(err.Error(), "0.5.0") {
		t.Fatalf("push under Plugin API 0.4: %v", err)
	}
	// A pull-only plugin serves no receive route.
	h, _ := newTestPlugin(t, nil)
	if status, _, _ := call(h, receiveRoute, receiveBody("GET", "", nil, nil)); status != 404 && status != 405 {
		t.Fatalf("a pull-only plugin answered receive %d", status)
	}
}

func routeReceiveBody(kind, route, method, path string, body any) []byte {
	rawBody, _ := json.Marshal(body)
	raw, _ := json.Marshal(map[string]any{
		"invocation_id": "route-inv-1", "contribution": "connector", "organization_id": "org-1", "configuration": map[string]any{},
		"connector":  map[string]any{"instance_id": "route-1", "kind": kind, "corpus_id": "corpus-1", "source_namespace": kind, "config": map[string]any{}},
		"credential": map[string]any{"token": secret}, "checkpoint": nil, "now": "2026-09-29T09:00:00Z", "reads_today": 0,
		"request": map[string]any{"method": method, "query": "", "headers": map[string][]string{}, "body_base64": base64.StdEncoding.EncodeToString(rawBody), "path": path},
		"route":   route, "body": body,
	})
	return raw
}

func TestDeclaredRoutesDispatchTypedBodiesAndIsolateKinds(t *testing.T) {
	p, err := New("testdata/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	p.MustConnector("events", fake{}).MustConnector("alerts", fake{})
	var eventCalls, alertCalls int
	if err := p.Route("events", "event", func(_ context.Context, req *ReceiveRequest) (*Delivery, error) {
		eventCalls++
		if req.Route != "event" || req.Request.Method != "POST" || req.Request.Path != "events/news" || string(req.Body) != `{"text":"hello"}` {
			t.Fatalf("events route request: route=%q method=%q path=%q body=%s", req.Route, req.Request.Method, req.Request.Path, req.Body)
		}
		return Accept(Item{RecordKey: "event-1", Content: Text("hello")}), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Route("alerts", "event", func(_ context.Context, req *ReceiveRequest) (*Delivery, error) {
		alertCalls++
		if string(req.Body) != `{"severity":"high"}` {
			t.Fatalf("alerts route body: %s", req.Body)
		}
		return Accept(Item{RecordKey: "alert-1", Content: Text("high")}), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Route("events", "challenge", func(_ context.Context, req *ReceiveRequest) (*Delivery, error) {
		if req.Request.Method != "GET" {
			t.Fatalf("challenge method %q", req.Request.Method)
		}
		return Respond(200, "text/plain", "ok"), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Route("events", "event", func(context.Context, *ReceiveRequest) (*Delivery, error) { return Accept(), nil }); err == nil {
		t.Fatal("duplicate route registration succeeded")
	}
	if err := p.Route("events", "missing", func(context.Context, *ReceiveRequest) (*Delivery, error) { return Accept(), nil }); err == nil {
		t.Fatal("undeclared route registration succeeded")
	}
	if err := p.Route("events", "challenge", nil); err == nil {
		t.Fatal("nil route registration succeeded")
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	status, out, raw := call(h, receiveRoute, routeReceiveBody("events", "event", "POST", "events/news", map[string]any{"text": "hello"}))
	if status != 200 || out["verdict"] != "accepted" {
		t.Fatalf("events route status %d: %s", status, raw)
	}
	status, out, raw = call(h, receiveRoute, routeReceiveBody("alerts", "event", "POST", "alerts/critical", map[string]any{"severity": "high"}))
	if status != 200 || out["verdict"] != "accepted" || eventCalls != 1 || alertCalls != 1 {
		t.Fatalf("alerts route status %d calls=(%d,%d): %s", status, eventCalls, alertCalls, raw)
	}
}

func TestDeclaredRoutesRejectUnknownMethodPathAndBodyBeforeCallingHandler(t *testing.T) {
	p, err := New("testdata/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	p.MustConnector("events", fake{}).MustConnector("alerts", fake{})
	calls := 0
	if err := p.Route("events", "event", func(context.Context, *ReceiveRequest) (*Delivery, error) {
		calls++
		return Accept(), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Route("alerts", "event", func(context.Context, *ReceiveRequest) (*Delivery, error) { return Accept(), nil }); err != nil {
		t.Fatal(err)
	}
	if err := p.Route("events", "challenge", func(context.Context, *ReceiveRequest) (*Delivery, error) {
		return Respond(200, "text/plain", "ok"), nil
	}); err != nil {
		t.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, route, method, path, code string
		body                            any
	}{
		{"unknown route", "missing", "POST", "events/news", "unknown_route", map[string]any{"text": "hello"}},
		{"wrong method", "event", "GET", "events/news", "invalid_request", map[string]any{"text": "hello"}},
		{"wrong path", "event", "POST", "alerts/news", "invalid_request", map[string]any{"text": "hello"}},
		{"empty path segment", "event", "POST", "events/", "invalid_request", map[string]any{"text": "hello"}},
		{"dot path segment", "event", "POST", "events/.", "invalid_request", map[string]any{"text": "hello"}},
		{"body schema", "event", "POST", "events/news", "invalid_request", map[string]any{"severity": "high"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, out, raw := call(h, receiveRoute, routeReceiveBody("events", tc.route, tc.method, tc.path, tc.body))
			if status != 400 || out["code"] != tc.code || out["retryable"] != false {
				t.Fatalf("status %d: %s", status, raw)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("invalid declared route requests reached handler %d times", calls)
	}
}

func TestRouteOnlyPushKindRefusesLegacyReceive(t *testing.T) {
	p, err := New("testdata/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	p.MustConnector("events", fake{}).MustConnector("alerts", fake{})
	if err := p.Route("events", "event", func(context.Context, *ReceiveRequest) (*Delivery, error) { return Accept(), nil }); err != nil {
		t.Fatal(err)
	}
	if err := p.Route("events", "challenge", func(context.Context, *ReceiveRequest) (*Delivery, error) {
		return Respond(200, "text/plain", "ok"), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Route("alerts", "event", func(context.Context, *ReceiveRequest) (*Delivery, error) { return Accept(), nil }); err != nil {
		t.Fatal(err)
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	status, out, raw := call(h, receiveRoute, receiveBody("GET", "", map[string][]string{}, nil))
	if status != 400 || out["code"] != "push_unsupported" {
		t.Fatalf("legacy route status %d: %s", status, raw)
	}
}

func TestRouteIndexIsFirstWinsAndImmutable(t *testing.T) {
	api := &ConnectorAPI{Routes: []ConnectorAPIRoute{
		{Name: "event", Method: "POST", Path: "events/{category}"},
		{Name: "challenge", Method: "GET", Path: "challenge"},
		{Name: "event", Method: "PUT", Path: "other"},
	}}
	index := newRouteIndex(api)
	for name, lookup := range map[string]func(string) *ConnectorAPIRoute{
		"index":  func(n string) *ConnectorAPIRoute { return index[n] },
		"linear": func(n string) *ConnectorAPIRoute { return declaredRoute(api, n) },
	} {
		if got := lookup("event"); got == nil || got.Method != "POST" || got.Path != "events/{category}" {
			t.Fatalf("%s: duplicate route name resolved to %+v, want the first declaration", name, got)
		}
		if got := lookup("missing"); got != nil {
			t.Fatalf("%s: undeclared route resolved to %+v", name, got)
		}
	}
	if newRouteIndex(nil) != nil || declaredRoute(nil, "event") != nil {
		t.Fatal("a kind without an API declaration has routes")
	}
	api.Routes[0].Method = "DELETE"
	api.Routes = append(api.Routes[:0:0], ConnectorAPIRoute{Name: "replaced", Method: "GET", Path: "x"})
	if got := index["event"]; got == nil || got.Method != "POST" || got.Path != "events/{category}" {
		t.Fatalf("index followed a mutation of ConnectorAPI.Routes: %+v", got)
	}
	if index["replaced"] != nil {
		t.Fatal("index picked up a route added after it was built")
	}
}

func TestDeclaredRoutesIgnoreManifestMutationAfterNew(t *testing.T) {
	p, err := New("testdata/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	p.MustConnector("events", fake{}).MustConnector("alerts", fake{})
	calls := 0
	for _, r := range [][2]string{{"events", "event"}, {"events", "challenge"}, {"alerts", "event"}} {
		if err := p.Route(r[0], r[1], func(context.Context, *ReceiveRequest) (*Delivery, error) {
			calls++
			return Accept(), nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	api := p.Manifest().Connector.Kinds["events"].API
	api.Routes[0].Method, api.Routes[0].Path = "PUT", "elsewhere"
	api.Routes = append(api.Routes, ConnectorAPIRoute{Name: "late", Method: "POST", Path: "late", Auth: "quivr_key"})
	status, out, raw := call(h, receiveRoute, routeReceiveBody("events", "event", "POST", "events/news", map[string]any{"text": "hello"}))
	if status != 200 || out["verdict"] != "accepted" || calls != 1 {
		t.Fatalf("declared route after manifest mutation: status %d calls %d: %s", status, calls, raw)
	}
	status, out, raw = call(h, receiveRoute, routeReceiveBody("events", "late", "POST", "late", map[string]any{}))
	if status != 400 || out["code"] != "unknown_route" || calls != 1 {
		t.Fatalf("route added after New: status %d calls %d: %s", status, calls, raw)
	}
}

func TestReceiveEmptyBodyIsNonNil(t *testing.T) {
	want, err := base64.StdEncoding.DecodeString("")
	if err != nil || want == nil {
		t.Fatalf("DecodeString(\"\") = %v, %v", want, err)
	}
	var got []byte
	gotSet := false
	p := newPushPlugin(t, nil, func(r *ReceiveRequest) (*Delivery, error) {
		got, gotSet = r.Request.Body(), true
		return Respond(200, "text/plain", "ok"), nil
	})
	h, err := p.Handler()
	if err != nil {
		t.Fatal(err)
	}
	status, _, raw := call(h, receiveRoute, receiveBody("GET", "", map[string][]string{}, nil))
	if status != 200 || !gotSet {
		t.Fatalf("status %d: %s", status, raw)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("Body() = %#v, want a non-nil empty slice like DecodeString(\"\")", got)
	}
}

func TestFetchReportsACoherentPushStatus(t *testing.T) {
	for name, c := range map[string]struct {
		push *PushStatus
		ok   bool
	}{
		"active, relaxed pull": {PushIsActive(15 * 60e9), true},
		"failed access":        {PushHasFailed(ClassAccess, "webhook_invalid"), true},
		"pending with reason":  {PushIsPending("public_url_missing"), true},
		"failed without class": {&PushStatus{State: PushFailed, Code: "x"}, false},
		"pending, relaxed":     {&PushStatus{State: PushPending, PollIntervalSeconds: 900}, false},
		"interval too short":   {PushIsActive(10e9), false},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPushPlugin(t, func(*FetchRequest) (*Page, error) {
				return &Page{Checkpoint: map[string]any{}, Push: c.push}, nil
			}, nil)
			h, _ := p.Handler()
			status, out, raw := call(h, "/v0/contributions/connector/fetch", fetchBody(func(m map[string]any) {
				m["connector"] = map[string]any{"instance_id": "c-1", "kind": "alerts", "config": map[string]any{}}
			}))
			if c.ok != (status == 200) {
				t.Fatalf("status %d: %s", status, raw)
			}
			if c.ok && out["push"].(map[string]any)["state"] != c.push.State {
				t.Fatalf("push status not sent: %s", raw)
			}
		})
	}
	// A pull-only plugin reports no push status.
	h, _ := newTestPlugin(t, func(*FetchRequest) (*Page, error) {
		return &Page{Checkpoint: map[string]any{}, Push: PushIsActive(0)}, nil
	})
	if status, _, raw := call(h, "/v0/contributions/connector/fetch", fetchBody(nil)); status != 500 {
		t.Fatalf("status %d: %s", status, raw)
	}
}

var (
	benchmarkMatchRoutePath bool
	benchmarkHeader         string
	benchmarkRoute          *ConnectorAPIRoute
	benchmarkEncoded        []byte
)

func legacyMatchRoutePath(pattern, path string) bool {
	patterns, actual := strings.Split(pattern, "/"), strings.Split(path, "/")
	if len(patterns) != len(actual) {
		return false
	}
	for i, segment := range actual {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
		if !strings.HasPrefix(patterns[i], "{") && patterns[i] != segment {
			return false
		}
	}
	return true
}

func TestMatchRoutePathParity(t *testing.T) {
	cases := []struct{ pattern, path string }{
		{"", ""},
		{"/", ""},
		{"", "/"},
		{"/", "/"},
		{"events/{category}", "events/news"},
		{"events/{category}", "events/."},
		{"events/{category}", "events/.."},
		{"events/{category}", "events/"},
		{"events/{category}", "/events/news"},
		{"events/{category}", "events/news/extra"},
		{"events//news", "events//news"},
		{"events/{category}/items/{id}", "events/news/items/42"},
		{"{a}/{b}/{c}", "one/two/three"},
		{"{a}/{b}", "one/two/three"},
		{"one/two", "{a}/{b}"},
		{"é/{name}", "é/naïve"},
	}
	for _, tc := range cases {
		if got, want := matchRoutePath(tc.pattern, tc.path), legacyMatchRoutePath(tc.pattern, tc.path); got != want {
			t.Fatalf("matchRoutePath(%q, %q) = %t, want %t", tc.pattern, tc.path, got, want)
		}
	}
	segments := []string{"", ".", "..", "a", "b", "{x}", "{", "}", "x{y}", "é", "a b"}
	for _, p := range segments {
		for _, p2 := range segments {
			pattern := p + "/" + p2
			for _, a := range segments {
				for _, a2 := range segments {
					path := a + "/" + a2
					if got, want := matchRoutePath(pattern, path), legacyMatchRoutePath(pattern, path); got != want {
						t.Fatalf("matchRoutePath(%q, %q) = %t, want %t", pattern, path, got, want)
					}
				}
			}
		}
	}
}

func TestMatchRoutePathZeroAlloc(t *testing.T) {
	if allocs := testing.AllocsPerRun(100, func() {
		benchmarkMatchRoutePath = matchRoutePath("events/{category}/items/{id}", "events/news/items/42")
	}); allocs != 0 {
		t.Fatalf("matchRoutePath allocated %v times per run", allocs)
	}
}

func legacyHeader(r *RelayedRequest, name string) string {
	if values := r.Headers[strings.ToLower(name)]; len(values) > 0 {
		return values[0]
	}
	return ""
}

func TestHeaderParity(t *testing.T) {
	r := &RelayedRequest{Headers: map[string][]string{
		"x-signature":  {"sig-1"},
		"x-empty":      {},
		"":             {"empty-name"},
		"content-type": {"application/json"},
		"ünicode":      {"unicode"},
	}}
	names := []string{
		"x-signature", "X-Signature", "X-SIGNATURE", "x-Empty", "X-EMPTY",
		"", "Content-Type", "content-type", "Ünicode", "ünicode", "missing", "x-unknown",
	}
	for _, name := range names {
		if got, want := r.Header(name), legacyHeader(r, name); got != want {
			t.Fatalf("Header(%q) = %q, want %q", name, got, want)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() {
		benchmarkHeader = r.Header("x-signature")
	}); allocs != 0 {
		t.Fatalf("Header allocated %v times per run for an already-lowercase name", allocs)
	}
}

func legacyEncodeDelivery(p *Plugin, d *Delivery) ([]byte, string) {
	if d == nil {
		return nil, "Receive returned no delivery and no error"
	}
	accepted := d.Verdict == VerdictAccepted
	switch {
	case d.Verdict != VerdictAccepted && d.Verdict != VerdictRefused:
		return nil, fmt.Sprintf("verdict %q is neither accepted nor refused", d.Verdict)
	case accepted && (d.Status < 200 || d.Status > 299):
		return nil, fmt.Sprintf("an accepted delivery answers the source with a 2xx status, not %d", d.Status)
	case !accepted && (d.Status < 400 || d.Status > 499):
		return nil, fmt.Sprintf("a refused delivery answers the source with a 4xx status, not %d", d.Status)
	case !accepted && len(d.Items) > 0:
		return nil, "a refused delivery carries no items"
	case len(d.Items) > p.m.maxItems:
		return nil, fmt.Sprintf("%d items exceed max_items %d", len(d.Items), p.m.maxItems)
	case len(d.Body) > 64<<10:
		return nil, fmt.Sprintf("the answer body is %d bytes; the source is answered at most 64 KiB", len(d.Body))
	}
	for _, item := range d.Items {
		if item.Content != nil && item.Content.Kind == "manifest" && len(item.Content.Parts) == 0 {
			return nil, fmt.Sprintf("item %q of a delivery has no Manifest Parts", item.RecordKey)
		}
		if len(item.Attachments) > 0 {
			return nil, fmt.Sprintf("item %q of a delivery carries attachments; a pull run returns them", item.RecordKey)
		}
	}
	out := deliveryJSON{Verdict: d.Verdict, Items: d.Items, Reads: d.Reads}
	out.Response.Status, out.Response.ContentType, out.Response.Body = d.Status, d.ContentType, d.Body
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil, "the delivery is not JSON-encodable: " + err.Error()
	}
	if buf.Len() > p.m.maxBytes {
		return nil, fmt.Sprintf("the response is %d bytes; max_response_bytes is %d", buf.Len(), p.m.maxBytes)
	}
	if err := validate("plugins/v0/connector-receive-response.schema.json", buf.Bytes()); err != nil {
		return nil, "the delivery does not match the response schema: " + err.Error()
	}
	return buf.Bytes(), ""
}

func TestEncodeDeliveryParity(t *testing.T) {
	p, err := New("testdata/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	tooMany := make([]Item, p.m.maxItems+1)
	for i := range tooMany {
		tooMany[i] = Item{RecordKey: fmt.Sprintf("record-%d", i), Content: Text("body")}
	}
	cases := []struct {
		name     string
		delivery *Delivery
	}{
		{"accepted empty", Accept()},
		{"accepted text", Accept(Item{RecordKey: "a", Revision: "1", Content: Text("fog")})},
		{"accepted manifest", Accept(Item{RecordKey: "a", Content: NewManifest(TextPart("body", "body", "fog"), TextPart("title", "title", "alert"))})},
		{"refused", Refuse(401, "bad signature")},
		{"accepted 4xx", &Delivery{Verdict: VerdictAccepted, Status: 400}},
		{"refused 2xx", &Delivery{Verdict: VerdictRefused, Status: 200}},
		{"refused with items", &Delivery{Verdict: VerdictRefused, Status: 401, Items: []Item{{RecordKey: "a"}}}},
		{"unknown verdict", &Delivery{Verdict: "maybe", Status: 200}},
		{"empty manifest", Accept(Item{RecordKey: "a", Content: NewManifest()})},
		{"attachments", Accept(Item{RecordKey: "a", Content: NewManifest(TextPart("b", "body", "x")), Attachments: []Attachment{{Key: "f", Role: "attachment", MediaType: "text/plain", Ref: "r"}}})},
		{"too many items", Accept(tooMany...)},
		{"oversized body", Respond(200, "text/plain", strings.Repeat("x", 64<<10+1))},
		{"no delivery", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotBody, gotProblem := p.encodeDelivery(tc.delivery)
			wantBody, wantProblem := legacyEncodeDelivery(p, tc.delivery)
			if gotProblem != wantProblem {
				t.Fatalf("problem = %q, want %q", gotProblem, wantProblem)
			}
			if !bytes.Equal(gotBody, wantBody) {
				t.Fatalf("body = %s, want %s", gotBody, wantBody)
			}
		})
	}
}

func BenchmarkMatchRoutePath(b *testing.B) {
	cases := []struct{ name, pattern, path string }{
		{"template", "events/{category}/items/{id}", "events/news/items/42"},
		{"literal", "events/news/items/42", "events/news/items/42"},
		{"dot", "events/{category}", "events/.."},
	}
	for _, tc := range cases {
		b.Run("legacy/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchmarkMatchRoutePath = legacyMatchRoutePath(tc.pattern, tc.path)
			}
		})
		b.Run("optimized/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchmarkMatchRoutePath = matchRoutePath(tc.pattern, tc.path)
			}
		})
	}
}

func BenchmarkHeader(b *testing.B) {
	r := &RelayedRequest{Headers: map[string][]string{
		"x-signature":  {"sig-1"},
		"content-type": {"application/json"},
	}}
	for _, tc := range []struct{ name, header string }{
		{"lowercase", "x-signature"},
		{"mixedcase", "X-Signature"},
	} {
		b.Run("legacy/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchmarkHeader = legacyHeader(r, tc.header)
			}
		})
		b.Run("optimized/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				benchmarkHeader = r.Header(tc.header)
			}
		})
	}
}

func BenchmarkDeclaredRouteLookup(b *testing.B) {
	routes := make([]ConnectorAPIRoute, 256)
	for i := range routes {
		routes[i] = ConnectorAPIRoute{Name: fmt.Sprintf("route-%03d", i)}
	}
	api := &ConnectorAPI{Routes: routes}
	target := routes[len(routes)-1].Name
	index := newRouteIndex(api)
	b.Run("linear", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchmarkRoute = declaredRoute(api, target)
		}
	})
	b.Run("indexed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchmarkRoute = index[target]
		}
	})
}

func BenchmarkEncodeDelivery(b *testing.B) {
	p, err := New("testdata/routes.json")
	if err != nil {
		b.Fatal(err)
	}
	items := make([]Item, 8)
	for i := range items {
		items[i] = Item{
			RecordKey: fmt.Sprintf("record-%d", i),
			Revision:  "1",
			Content:   NewManifest(TextPart("body", "body", strings.Repeat("text ", 16))),
		}
	}
	d := Accept(items...)
	d.Body = `{"ok":true}`
	d.ContentType = "application/json"
	b.Run("legacy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchmarkEncoded, _ = legacyEncodeDelivery(p, d)
		}
	})
	b.Run("optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchmarkEncoded, _ = p.encodeDelivery(d)
		}
	})
}
