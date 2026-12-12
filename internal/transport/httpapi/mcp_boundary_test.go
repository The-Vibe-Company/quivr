package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
)

// The two protocol paths of the SDK: before 2026-07-28 it ties no tool call to
// its HTTP request; from 2026-07-28 it does, and every request carries its own
// protocol metadata.
const (
	legacyProtocol  = "2025-06-18"
	currentProtocol = "2026-07-28"
)

// mcpRPC returns the headers and body of one JSON-RPC call under a protocol.
func mcpRPC(protocol, method string, params map[string]any) (http.Header, string) {
	header := http.Header{}
	if params == nil {
		params = map[string]any{}
	}
	if protocol == currentProtocol {
		header.Set("Mcp-Protocol-Version", protocol)
		header.Set("Mcp-Method", method)
		if name, ok := params["name"].(string); ok {
			header.Set("Mcp-Name", name)
		}
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    protocol,
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "owner-test", "version": "0"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	return header, string(body)
}

func mcpToolRPC(protocol, tool string, args map[string]any) (http.Header, string) {
	return mcpRPC(protocol, "tools/call", map[string]any{"name": tool, "arguments": args})
}

// mcpRequest builds a POST /mcp request for a key, with the delegated context
// when the key is the delegated one. host replaces the Host header when set.
func mcpRequest(ctx context.Context, server *httptest.Server, key, host string, extra http.Header, body string) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, "POST", server.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if key == mcpDelegated {
		req.Header.Set("X-Quivr-Actor", mcpActor)
		req.Header.Set("X-Quivr-Principals", "group:a")
	}
	for name, values := range extra {
		req.Header[name] = values
	}
	if host != "" {
		req.Host = host
	}
	return req
}

func mcpSend(t *testing.T, req *http.Request) (int, string, http.Header) {
	t.Helper()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out), res.Header
}

// Host and Origin are checked on real loopback connections. The SDK's
// loopback rule stays on for direct traffic; a same-host proxy that forwards
// the public Host is served only when its network is a trusted proxy network
// and the Host is exactly the public one; a browser from another origin is
// refused; a native client, which sends no Origin, is served. Ordinary and
// delegated keys get the same answers.
func TestMCPEndpointHostAndOriginBoundary(t *testing.T) {
	const public = "https://quivr.example.test"
	loopbackProxies := httpapi.WithTrustedPushProxies([]string{"127.0.0.0/8"})
	type probe struct {
		host, origin, fetchSite string
		want                    int
	}
	ipv6Proxy := []probe{
		{"[2001:db8::1]", "", "", 200},
		{"[2001:db8::1]:443", "", "", 200},
		{"[2001:DB8::1]", "", "", 200},
		{"[2001:db8::1]", "https://[2001:db8::1]", "", 200},
		{"[2001:db8::1]", "https://[2001:db8::1]:443", "", 200},
		{"[2001:db8::1]:443", "https://[2001:db8::1]", "", 200},
		{"[2001:db8::1]:443", "https://[2001:db8::1]:443", "", 200},
		{"[2001:db8::1]", "http://[2001:db8::1]", "", 403},
		{"[2001:db8::1]", "https://[2001:db8::1]:8443", "", 403},
		{"[2001:db8::1]", "https://[2001:db8::2]", "", 403},
		{"[2001:db8::1]:8443", "", "", 403},
		{"[2001:db8::2]", "", "", 403},
		{"2001:db8::1", "", "", 403},
		{"[2001:db8::1]:", "", "", 403},
	}
	for _, deployment := range []struct {
		name    string
		options []httpapi.Option
		probes  []probe
	}{
		{"local, no proxy", nil, []probe{
			{"", "", "", 200},
			{"localhost:8080", "", "", 200},
			{"quivr.example.test", "", "", 403},
			{"quivr.example.test:443", "", "", 403},
			{"", "{self}", "", 200},
			{"", "https://evil.example.test", "", 403},
			{"", "{self-tls}", "", 403},
			{"", "{self}/", "", 403},
			{"", "null", "", 403},
			// A loopback IPv6 literal, with and without the default port.
			{"[::1]:8080", "", "", 200},
			{"[::1]:8080", "http://[::1]:8080", "", 200},
			{"[::1]:8080", "https://[::1]:8080", "", 403},
			{"[::1]:8080", "http://[::1]:9090", "", 403},
			{"[::1]", "http://[::1]", "", 200},
			{"[::1]", "http://[::1]:80", "", 200},
			{"[::1]:80", "http://[::1]", "", 200},
			{"[::1]", "https://[::1]", "", 403},
			{"[::1]", "http://[::1]:8080", "", 403},
			{"", "", "same-origin", 200},
			{"", "", "none", 200},
			{"", "", "same-site", 403},
			{"", "", "cross-site", 403},
		}},
		{"same-host proxy", []httpapi.Option{httpapi.WithMCP(public), loopbackProxies}, []probe{
			{"", "", "", 200},
			{"quivr.example.test", "", "", 200},
			{"QUIVR.example.test:443", "", "", 200},
			{"evil.example.test", "", "", 403},
			{"quivr.example.test:8443", "", "", 403},
			{"quivr.example.test", "https://quivr.example.test", "", 200},
			{"quivr.example.test", "https://quivr.example.test:443", "", 200},
			{"quivr.example.test:443", "https://quivr.example.test", "", 200},
			{"quivr.example.test", "http://quivr.example.test", "", 403},
			{"quivr.example.test", "https://quivr.example.test:8443", "", 403},
			{"quivr.example.test", "https://quivr.example.test/", "", 403},
			{"quivr.example.test", "https://evil.example.test", "", 403},
			{"quivr.example.test", "", "cross-site", 403},
		}},
		// The same public IPv6 origin written with and without its default port
		// is one origin: Host selection and Origin matching agree on it.
		{"same-host proxy, IPv6 public URL with its port", []httpapi.Option{httpapi.WithMCP("https://[2001:db8::1]:443"), loopbackProxies}, ipv6Proxy},
		{"same-host proxy, IPv6 public URL without a port", []httpapi.Option{httpapi.WithMCP("https://[2001:DB8::1]"), loopbackProxies}, ipv6Proxy},
		{"public URL but an untrusted peer", []httpapi.Option{httpapi.WithMCP(public), httpapi.WithTrustedPushProxies([]string{"10.0.0.0/8"})}, []probe{
			{"quivr.example.test", "", "", 403},
			{"", "", "", 200},
		}},
		{"trusted peer but no public URL", []httpapi.Option{loopbackProxies}, []probe{
			{"quivr.example.test", "", "", 403},
			{"", "", "", 200},
		}},
	} {
		t.Run(deployment.name, func(t *testing.T) {
			server := mcpServer(t, deployment.options...)
			_, list := mcpRPC(legacyProtocol, "tools/list", nil)
			for _, key := range []string{mcpAlice, mcpDelegated} {
				for _, p := range deployment.probes {
					origin := strings.ReplaceAll(strings.ReplaceAll(p.origin, "{self-tls}", "https://"+strings.TrimPrefix(server.URL, "http://")), "{self}", server.URL)
					extra := http.Header{}
					if origin != "" {
						extra.Set("Origin", origin)
					}
					if p.fetchSite != "" {
						extra.Set("Sec-Fetch-Site", p.fetchSite)
					}
					status, body, _ := mcpSend(t, mcpRequest(context.Background(), server, key, p.host, extra, list))
					if status != p.want || (p.want == 200) != strings.Contains(body, `"tools"`) {
						t.Errorf("key %s, Host %q, Origin %q, Sec-Fetch-Site %q: status %d body %.120s; want %d", key[:9], p.host, origin, p.fetchSite, status, body, p.want)
					}
				}
			}
		})
	}

	// Two Origin headers are never one origin.
	server := mcpServer(t)
	_, list := mcpRPC(legacyProtocol, "tools/list", nil)
	status, _, _ := mcpSend(t, mcpRequest(context.Background(), server, mcpAlice, "", http.Header{"Origin": {server.URL, server.URL}}, list))
	if status != 403 {
		t.Errorf("two Origin headers: status %d; want 403", status)
	}

	// A refused origin gets the public error body and is audited like any refusal.
	sink := &auditSink{}
	server = mcpServer(t, httpapi.WithAudit(sink))
	status, body, _ := mcpSend(t, mcpRequest(context.Background(), server, mcpAlice, "", http.Header{"Origin": {"https://evil.example.test"}}, list))
	var e map[string]any
	_ = json.Unmarshal([]byte(body), &e)
	if status != 403 || e["code"] != "forbidden" || len(sink.events) == 0 || sink.events[len(sink.events)-1].Action != "permission.refused" {
		t.Fatalf("foreign origin: status %d body %s audit %+v", status, body, sink.events)
	}
}

// blockingRecords holds a Record read until its context ends. It reports the
// deadline of that context when the read starts, and when it is released.
type blockingRecords struct {
	*lookupStore
	entered  chan time.Time
	released chan struct{}
}

func (b blockingRecords) Record(ctx context.Context, org, id string) (content.Record, error) {
	if id != "rec-block" {
		return b.lookupStore.Record(ctx, org, id)
	}
	deadline, _ := ctx.Deadline()
	b.entered <- deadline
	<-ctx.Done()
	b.released <- struct{}{}
	return content.Record{}, ctx.Err()
}

// signalled waits for a condition another goroutine reports. The bound only
// keeps a broken test from hanging.
func signalled(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never happened", what)
	}
}

// started waits for a blocked read to begin and returns its context deadline.
func started(t *testing.T, c <-chan time.Time) time.Time {
	t.Helper()
	select {
	case deadline := <-c:
		return deadline
	case <-time.After(10 * time.Second):
		t.Fatal("the blocked read never started")
		return time.Time{}
	}
}

// A tool call lives and dies with its HTTP request on every protocol version:
// a disconnect or the request deadline ends the work, and the caller of a
// deadline gets a retryable 503 instead of an empty answer.
func TestMCPToolCallsEndWithTheirRequest(t *testing.T) {
	for _, protocol := range []string{legacyProtocol, currentProtocol} {
		t.Run(protocol, func(t *testing.T) {
			entered, released := make(chan time.Time, 4), make(chan struct{}, 4)
			blocking := func(store *lookupStore) content.RecordReader { return blockingRecords{store, entered, released} }
			header, call := mcpToolRPC(protocol, "read_record", map[string]any{"record_id": "rec-block"})

			t.Run("disconnect", func(t *testing.T) {
				server := mcpServerReading(t, blocking)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				gone := make(chan struct{})
				go func() {
					defer close(gone)
					if res, err := http.DefaultClient.Do(mcpRequest(ctx, server, mcpAlice, "", header, call)); err == nil {
						res.Body.Close()
					}
				}()
				// The call runs under the request's own bound (25 s in production), not
				// an open-ended context, so a disconnect is not the only thing that ends it.
				if deadline := started(t, entered); deadline.IsZero() || time.Until(deadline) > 30*time.Second {
					t.Fatalf("the call's context deadline is %v; want the request deadline, at most 25 s away", deadline)
				}
				cancel()
				signalled(t, released, "the blocked read being released after the client left")
				signalled(t, gone, "the client returning")
			})

			t.Run("deadline", func(t *testing.T) {
				server := mcpServerReading(t, blocking, httpapi.WithMCPDeadline(100*time.Millisecond))
				begun := time.Now()
				status, body, _ := mcpSend(t, mcpRequest(context.Background(), server, mcpAlice, "", header, call))
				if deadline := started(t, entered); deadline.IsZero() || deadline.Sub(begun) > 5*time.Second {
					t.Fatalf("the call's context deadline is %v after the request began; want the 100ms request deadline", deadline.Sub(begun))
				}
				signalled(t, released, "the blocked read being released by the deadline")
				var e map[string]any
				_ = json.Unmarshal([]byte(body), &e)
				if status != http.StatusServiceUnavailable || e["code"] != "content_unavailable" || e["retryable"] != true {
					t.Fatalf("deadline: status %d body %s; want a retryable 503 content_unavailable", status, body)
				}
			})
		})
	}
}

// A routed search holds an admission slot while it runs. When its MCP request
// ends the slot is released, instead of staying taken for a call nobody awaits.
func TestMCPSearchReleasesAdmissionWhenTheRequestEnds(t *testing.T) {
	set, err := plugins.LoadPins([]plugins.PinConfig{{Manifest: "../../../sdks/go/examples/fusion-retriever/quivr-plugin.yaml", Endpoint: "http://127.0.0.1:1"}})
	if err != nil {
		t.Fatal(err)
	}
	live, err := plugins.NewLive("mcp-admission", set)
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []string{legacyProtocol, currentProtocol} {
		t.Run(protocol, func(t *testing.T) {
			route := &heldSearchRouting{arrived: make(chan struct{}, 4)}
			limiter := httpapi.NewSearchAdmission(httpapi.SearchAdmissionConfig{})
			server := mcpServerOver(t, func(s *lookupStore) content.RecordReader { return s },
				retrieval.Service{Routing: route, ProfilesRouter: pluginhttp.NewLiveRetriever(live, nil)}, httpapi.WithSearchAdmission(limiter))
			header, call := mcpToolRPC(protocol, "search", map[string]any{"query": "library", "corpus_ids": []string{"corpus_a"}, "profile": "deep"})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			gone := make(chan struct{})
			go func() {
				defer close(gone)
				if res, err := http.DefaultClient.Do(mcpRequest(ctx, server, mcpAlice, "", header, call)); err == nil {
					res.Body.Close()
				}
			}()
			signalled(t, route.arrived, "the search reaching its routing")
			if inUse := limiter.Stats().InUse; inUse != 1 {
				t.Fatalf("slots in use while the search runs: %d; want 1", inUse)
			}
			cancel()
			signalled(t, gone, "the client returning")
			deadline := time.Now().Add(10 * time.Second)
			for limiter.Stats().InUse != 0 {
				if time.Now().After(deadline) {
					t.Fatalf("slots still in use after the request ended: %+v", limiter.Stats())
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

// The endpoint is JSON over POST and nothing else: any other method is
// refused by Quivr itself, a subscription stream is refused rather than opened
// as server-sent events, and no tool-list change is advertised.
func TestMCPEndpointIsJSONOverPostOnly(t *testing.T) {
	server := mcpServer(t)
	for _, method := range []string{"GET", "DELETE", "PUT", "PATCH", "HEAD", "OPTIONS"} {
		req, _ := http.NewRequest(method, server.URL+"/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+mcpAlice)
		req.Header.Set("Mcp-Session-Id", "any")
		status, body, header := mcpSend(t, req)
		var e map[string]any
		_ = json.Unmarshal([]byte(body), &e)
		if status != http.StatusMethodNotAllowed || header.Get("Allow") != "POST" || (method != "HEAD" && e["code"] != "method_not_allowed") {
			t.Errorf("%s /mcp: status %d Allow %q body %s; want 405 POST method_not_allowed", method, status, header.Get("Allow"), body)
		}
	}

	listen := func(protocol string) (http.Header, string) {
		return mcpRPC(protocol, "subscriptions/listen", map[string]any{"filter": map[string]any{}})
	}
	for _, protocol := range []string{legacyProtocol, currentProtocol} {
		header, body := listen(protocol)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		status, out, h := mcpSend(t, mcpRequest(ctx, server, mcpAlice, "", header, body))
		cancel()
		var reply struct {
			Error struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal([]byte(out), &reply)
		if status != http.StatusBadRequest || reply.Error.Code != -32601 || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
			t.Errorf("%s, subscriptions/listen: status %d type %q body %s; want 400, method not found, JSON", protocol, status, h.Get("Content-Type"), out)
		}
	}

	header, initialize := mcpRPC(legacyProtocol, "initialize", map[string]any{"protocolVersion": legacyProtocol, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "owner-test", "version": "0"}})
	status, out, _ := mcpSend(t, mcpRequest(context.Background(), server, mcpAlice, "", header, initialize))
	var reply struct {
		Result struct {
			Capabilities map[string]map[string]any `json:"capabilities"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &reply); err != nil || status != 200 {
		t.Fatalf("initialize: status %d body %s", status, out)
	}
	if _, ok := reply.Result.Capabilities["tools"]; !ok || reply.Result.Capabilities["tools"]["listChanged"] == true || len(reply.Result.Capabilities["resources"]) != 0 {
		t.Fatalf("capabilities %v; want tools without listChanged and nothing to subscribe to", reply.Result.Capabilities)
	}
}

// One message per POST: a batch, of any size and with any content, is declined
// before a call runs, so a request cannot multiply the work or the results it
// buys with one body. Single messages are unchanged.
func TestMCPEndpointDeclinesBatches(t *testing.T) {
	server := mcpServer(t)
	single := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	many := "[" + strings.Repeat(single+",", 999) + single + "]"
	listen := `[{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{}}]`
	for name, payload := range map[string]string{"empty": "[]", "one": "[" + single + "]", "indented": "\n\t [" + single + "]", "a thousand calls": many, "with a subscription": listen} {
		for _, protocol := range []string{legacyProtocol, currentProtocol} {
			header, _ := mcpRPC(protocol, "tools/list", nil)
			status, out, h := mcpSend(t, mcpRequest(context.Background(), server, mcpAlice, "", header, payload))
			var reply struct {
				Error struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(out), &reply)
			if status != http.StatusBadRequest || reply.Error.Code != -32600 || !strings.HasPrefix(h.Get("Content-Type"), "application/json") || strings.Contains(out, `"tools"`) {
				t.Errorf("%s batch, %s: status %d body %.160s; want 400 invalid request and no call", name, protocol, status, out)
			}
		}
	}
	if len(many) < 40000 || len(many) > 1<<20 {
		t.Fatalf("the over-limit batch is %d bytes; it must fit the body limit to test the batch rule", len(many))
	}
	_, list := mcpRPC(legacyProtocol, "tools/list", nil)
	if status, out, _ := mcpSend(t, mcpRequest(context.Background(), server, mcpAlice, "", nil, list)); status != 200 || !strings.Contains(out, `"tools"`) {
		t.Fatalf("a single message: status %d body %.120s; want it served", status, out)
	}
}

// The request deadline starts when the handler is entered, not when the body
// has been read: a body that takes most of the budget leaves the rest to the
// call, and one that takes all of it gets the retryable 503 before any tool
// starts.
func TestMCPDeadlineIncludesReadingTheBody(t *testing.T) {
	const budget = 150 * time.Millisecond
	entered, released := make(chan time.Time, 4), make(chan struct{}, 4)
	handler := mcpHandler(t, func(store *lookupStore) content.RecordReader { return blockingRecords{store, entered, released} },
		retrieval.Service{}, httpapi.WithMCPDeadline(budget))
	server := httptest.NewUnstartedServer(handler)
	// A write timeout, as the public listener has; ample, so that only the
	// deadline under test decides the outcome.
	server.Config.WriteTimeout = 5 * time.Second
	server.Start()
	t.Cleanup(server.Close)

	header, call := mcpToolRPC(legacyProtocol, "read_record", map[string]any{"record_id": "rec-block"})
	half := len(call) / 2
	body, feed := io.Pipe()
	req := mcpRequest(context.Background(), server, mcpAlice, "", header, "")
	req.Body, req.ContentLength = body, -1
	go func() {
		_, _ = feed.Write([]byte(call[:half]))
		time.Sleep(budget + 50*time.Millisecond) // the body outlives the budget
		_, _ = feed.Write([]byte(call[half:]))
		feed.Close()
	}()
	status, out, _ := mcpSend(t, req)
	var e map[string]any
	_ = json.Unmarshal([]byte(out), &e)
	if status != http.StatusServiceUnavailable || e["code"] != "content_unavailable" || e["retryable"] != true {
		t.Fatalf("a body that outlives the budget: status %d body %s; want a retryable 503", status, out)
	}
	select {
	case <-entered:
		t.Fatal("a tool started after the request's budget was spent reading the body")
	default:
	}
}
