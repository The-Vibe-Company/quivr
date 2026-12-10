package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpAlice     = "mcp-alice-token-0123456789abcdef0123456789"
	mcpBob       = "mcp-bob-token-0123456789abcdef0123456789abc"
	mcpDelegated = "mcp-delegated-token-0123456789abcdef012345"
	mcpActor     = "38e61a6d8a6f4849aca7b0f7dd7880d6"
)

// scopedCorpora lists the Corpora of the caller's scope only, as the store does.
type scopedCorpora struct{ knownCorpora }

func (scopedCorpora) List(_ context.Context, scope corpus.Scope, after string, limit int) ([]corpus.Corpus, error) {
	out := []corpus.Corpus{}
	for _, id := range []string{"corpus_a", "corpus_b"} {
		if id > after && scope.Contains(id) && len(out) < limit {
			out = append(out, corpus.Corpus{ID: id, Name: "Example corpus", Retrieval: map[string]any{}})
		}
	}
	return out, nil
}

// mcpServer serves the public API with the MCP endpoint on a real listener.
// Alice and Bob each reach one Corpus; the delegated key reaches Corpus A and
// sees a Record with an ACL only to callers holding one of its principals.
func mcpServer(t *testing.T, options ...httpapi.Option) *httptest.Server {
	t.Helper()
	return mcpServerReading(t, func(store *lookupStore) content.RecordReader { return store }, options...)
}

// mcpServerReading is mcpServer with the Record reads wrapped by records.
func mcpServerReading(t *testing.T, records func(*lookupStore) content.RecordReader, options ...httpapi.Option) *httptest.Server {
	t.Helper()
	return mcpServerOver(t, records, retrieval.Service{}, options...)
}

// mcpServerOver is mcpServerReading with the given retrieval service.
func mcpServerOver(t *testing.T, records func(*lookupStore) content.RecordReader, search retrieval.Service, options ...httpapi.Option) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(mcpHandler(t, records, search, options...))
	t.Cleanup(server.Close)
	return server
}

// mcpHandler is the public API with the MCP endpoint, before any listener.
func mcpHandler(t *testing.T, records func(*lookupStore) content.RecordReader, search retrieval.Service, options ...httpapi.Option) http.Handler {
	t.Helper()
	store := &lookupStore{records: map[string]content.Record{}, acls: map[string][]string{}, versions: map[string]content.StoredVersion{}, blobs: map[string][]byte{}}
	store.add(t, "corpus_a", "rec-a", "ver-a", "alpha text")
	store.add(t, "corpus_a", "rec-a-secret", "ver-a-secret", "restricted text", "group:a")
	store.add(t, "corpus_b", "rec-b", "ver-b", "beta text")
	actions := []string{"content:read", "corpora:read", "search:query"}
	keys := map[string]corpus.Scope{
		mcpAlice:     {Organization: "org_a", Actions: actions, Corpora: []string{"corpus_a"}},
		mcpBob:       {Organization: "org_a", Actions: actions, Corpora: []string{"corpus_b"}},
		mcpDelegated: {Organization: "org_a", VisibilityMode: visibility.Enforce, Actions: actions, Corpora: []string{"corpus_a"}},
	}
	options = append([]httpapi.Option{httpapi.WithMCP("")}, options...)
	handler, err := httpapi.New(scopedCorpora{}, content.Service{RecordStore: records(store), Versions: store, Blobs: store}, search, uploads.Service{}, keys, catalogCursorKey, options...)
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

// callerHeaders adds the headers of one MCP caller to each request.
type callerHeaders struct{ http.Header }

func (c callerHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for name, values := range c.Header {
		r.Header[name] = values
	}
	return http.DefaultTransport.RoundTrip(r)
}

func mcpClient(t *testing.T, server *httptest.Server, token string, extra http.Header) *mcp.ClientSession {
	t.Helper()
	header := http.Header{"Authorization": {"Bearer " + token}}
	for name, values := range extra {
		header[name] = values
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "owner-test", Version: "0"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: callerHeaders{header}}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatalf("connect as %s: %v", token, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// mcpCall runs one tool and returns its JSON result, or the tool error text.
func mcpCall(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) (result map[string]any, failure string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", tool, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	if res.IsError {
		return nil, text.String()
	}
	if err := json.Unmarshal([]byte(text.String()), &result); err != nil {
		t.Fatalf("%s: result is not JSON: %q", tool, text.String())
	}
	return result, ""
}

func mcpCorpusIDs(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	listed, failure := mcpCall(t, session, "list_corpora", map[string]any{})
	if failure != "" {
		t.Fatalf("list_corpora: %s", failure)
	}
	ids := []string{}
	for _, item := range listed["items"].([]any) {
		ids = append(ids, item.(map[string]any)["corpus_id"].(string))
	}
	return ids
}

func rawMCP(t *testing.T, server *httptest.Server, method string, header http.Header, body string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, server.URL+"/mcp", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for name, values := range header {
		req.Header[name] = values
	}
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out), res.Header
}

const mcpListTools = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

// POST /mcp refuses a request before any tool runs unless it carries its own
// valid key and, for a delegated key, exactly one valid actor and one
// principals header: a missing context fails closed, never as an open read.
func TestMCPEndpointRefusesUnauthorizedRequests(t *testing.T) {
	server := mcpServer(t)
	bearer := func(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }
	delegated := func(set func(http.Header)) http.Header { h := bearer(mcpDelegated); set(h); return h }
	for _, tc := range []struct {
		name   string
		header http.Header
		want   int
		code   string
	}{
		{"no key", nil, 401, "invalid_api_key"},
		{"unknown key", bearer("unknown"), 401, "invalid_api_key"},
		{"delegated key without context", bearer(mcpDelegated), 403, "forbidden"},
		{"delegated key without principals", delegated(func(h http.Header) { h.Set("X-Quivr-Actor", mcpActor) }), 403, "forbidden"},
		{"delegated key without actor", delegated(func(h http.Header) { h.Set("X-Quivr-Principals", "group:a") }), 403, "forbidden"},
		{"delegated key with a repeated actor", delegated(func(h http.Header) {
			h["X-Quivr-Actor"] = []string{mcpActor, mcpActor}
			h.Set("X-Quivr-Principals", "group:a")
		}), 403, "forbidden"},
		{"delegated key with an invalid actor", delegated(func(h http.Header) { h.Set("X-Quivr-Actor", "invalid"); h.Set("X-Quivr-Principals", "group:a") }), 403, "forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body, _ := rawMCP(t, server, "POST", tc.header, mcpListTools)
			var e map[string]any
			_ = json.Unmarshal([]byte(body), &e)
			if status != tc.want || e["code"] != tc.code {
				t.Fatalf("status %d body %s; want %d %s", status, body, tc.want, tc.code)
			}
		})
	}
	// The endpoint is stateless: there is no session to open or close.
	for _, method := range []string{"GET", "DELETE"} {
		status, _, header := rawMCP(t, server, method, bearer(mcpAlice), "")
		if status != http.StatusMethodNotAllowed || header.Get("Allow") != "POST" {
			t.Fatalf("%s /mcp: status %d Allow %q; want 405 POST", method, status, header.Get("Allow"))
		}
	}
	// A body past the request limit is refused, not buffered.
	status, _, _ := rawMCP(t, server, "POST", bearer(mcpAlice), `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"pad":"`+strings.Repeat("x", 1<<20)+`"}}`)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: status %d; want 413", status)
	}
}

// Every tool call runs as the key of the HTTP request that carried it: two
// identities on one public listener see their own Corpora and Records only,
// also when their sessions interleave, and a delegated key sees a Record with
// an ACL only through a matching principal.
func TestMCPEndpointServesEachCallerItsOwnData(t *testing.T) {
	server := mcpServer(t)
	alice, bob := mcpClient(t, server, mcpAlice, nil), mcpClient(t, server, mcpBob, nil)

	if got := mcpCorpusIDs(t, alice); !slices.Equal(got, []string{"corpus_a"}) {
		t.Fatalf("alice lists %v; want [corpus_a]", got)
	}
	if got := mcpCorpusIDs(t, bob); !slices.Equal(got, []string{"corpus_b"}) {
		t.Fatalf("bob lists %v; want [corpus_b]", got)
	}
	record, failure := mcpCall(t, bob, "read_record", map[string]any{"record_id": "rec-b"})
	if failure != "" || !strings.Contains(string(mcpJSON(record)), "beta text") {
		t.Fatalf("bob reads his Record: %v %q", record, failure)
	}
	if _, failure := mcpCall(t, alice, "read_record", map[string]any{"record_id": "rec-b"}); !strings.Contains(failure, "not_found") {
		t.Fatalf("alice reading bob's Record: %q; want not_found", failure)
	}
	if _, failure := mcpCall(t, alice, "count_records", map[string]any{"corpus_id": "corpus_b"}); failure == "" {
		t.Fatal("alice counting bob's Corpus succeeded")
	}

	var wg sync.WaitGroup
	for range 8 {
		for token, want := range map[string]string{mcpAlice: "corpus_a", mcpBob: "corpus_b"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got := mcpCorpusIDs(t, mcpClient(t, server, token, nil)); !slices.Equal(got, []string{want}) {
					t.Errorf("concurrent caller lists %v; want [%s]", got, want)
				}
			}()
		}
	}
	wg.Wait()

	delegatedAs := func(principals string) *mcp.ClientSession {
		return mcpClient(t, server, mcpDelegated, http.Header{"X-Quivr-Actor": {mcpActor}, "X-Quivr-Principals": {principals}})
	}
	if record, failure := mcpCall(t, delegatedAs("group:a"), "read_record", map[string]any{"record_id": "rec-a-secret"}); failure != "" || !strings.Contains(string(mcpJSON(record)), "restricted text") {
		t.Fatalf("a matching principal reads the restricted Record: %v %q", record, failure)
	}
	if _, failure := mcpCall(t, delegatedAs("group:b"), "read_record", map[string]any{"record_id": "rec-a-secret"}); !strings.Contains(failure, "not_found") {
		t.Fatalf("another principal reading the restricted Record: %q; want not_found", failure)
	}
	if _, failure := mcpCall(t, delegatedAs("group:b"), "read_record", map[string]any{"record_id": "rec-a"}); failure != "" {
		t.Fatalf("an unrestricted Record stays readable: %q", failure)
	}
}

// The endpoint is the read profile: it lists the read tools and no tool that
// ingests, and refuses to run one by name.
func TestMCPEndpointOffersOnlyTheReadProfile(t *testing.T) {
	server := mcpServer(t)
	session := mcpClient(t, server, mcpAlice, nil)
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %s is not read-only", tool.Name)
		}
	}
	for _, want := range []string{"list_corpora", "search", "facets", "list_records", "count_records", "read_record", "list_search_profiles"} {
		if !slices.Contains(names, want) {
			t.Errorf("tools %v lack %s", names, want)
		}
	}
	for _, banned := range []string{"ingest_text", "read_receipt"} {
		if slices.Contains(names, banned) {
			t.Errorf("tools %v offer %s", names, banned)
		}
		if _, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: banned, Arguments: map[string]any{}}); err == nil {
			t.Errorf("calling %s did not fail", banned)
		}
	}
}

// A tool call runs on a goroutine of the MCP SDK, where net/http recovers
// nothing: a panic in the API fails that call and leaves the process serving.
func TestMCPToolCallPanicFailsTheCallNotTheProcess(t *testing.T) {
	server := mcpServerReading(t, func(store *lookupStore) content.RecordReader {
		return panickingLookupStore{lookupStore: store, panics: map[string]bool{"rec-panic": true}}
	})
	session := mcpClient(t, server, mcpAlice, nil)
	if _, failure := mcpCall(t, session, "read_record", map[string]any{"record_id": "rec-panic"}); failure == "" {
		t.Fatal("a call whose read panicked reported success")
	}
	if _, failure := mcpCall(t, session, "read_record", map[string]any{"record_id": "rec-a"}); failure != "" {
		t.Fatalf("the next call failed: %s", failure)
	}
}

// A tool call is logged and audited as the /v0 request it makes, under the
// correlation ID the MCP client sent, so one agent run can be followed.
func TestMCPToolCallsKeepTheCorrelationID(t *testing.T) {
	sink := &auditSink{}
	server := mcpServer(t, httpapi.WithAudit(sink), httpapi.WithReadAudit(true))
	session := mcpClient(t, server, mcpAlice, http.Header{"X-Correlation-Id": {"agent-run.42"}})
	if _, failure := mcpCall(t, session, "read_record", map[string]any{"record_id": "rec-a"}); failure != "" {
		t.Fatal(failure)
	}
	var read []string
	for _, e := range sink.events {
		if e.Action == "http.read" {
			read = append(read, e.RequestID+" "+e.Detail.Route)
		}
	}
	if !slices.Contains(read, "agent-run.42 /v0/records/{record_id}") {
		t.Fatalf("read audit events %v; want the Record read under agent-run.42", read)
	}
}

// Without WithMCP, and on the admin listener, /mcp does not exist.
func TestMCPEndpointIsOptInAndNeverOnTheAdminListener(t *testing.T) {
	keys := map[string]corpus.Scope{mcpAlice: {Organization: "org_a", Actions: []string{"content:read"}, Corpora: []string{"corpus_a"}}}
	adminKeys := map[string]corpus.Scope{"admin-token-0123456789abcdef0123456789abcdef": {Organization: "org_a", Actions: []string{"admin:read"}, Corpora: []string{"*"}}}
	plain, err := httpapi.New(nil, content.Service{}, retrieval.Service{}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	_, admin, err := httpapi.NewSplit(nil, content.Service{}, retrieval.Service{}, uploads.Service{}, keys, adminKeys, catalogCursorKey, httpapi.WithMCP(""))
	if err != nil {
		t.Fatal(err)
	}
	for name, handler := range map[string]http.Handler{"without the option": plain, "admin listener": admin} {
		for _, token := range []string{mcpAlice, "admin-token-0123456789abcdef0123456789abcdef"} {
			r := httptest.NewRequest("POST", "/mcp", strings.NewReader(mcpListTools))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound && w.Code != http.StatusUnauthorized {
				t.Errorf("%s: POST /mcp answered %d %s; want it absent", name, w.Code, w.Body)
			}
			if strings.Contains(w.Body.String(), `"tools"`) {
				t.Errorf("%s: POST /mcp listed tools", name)
			}
		}
	}
}

func mcpJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
