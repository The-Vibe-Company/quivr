package acceptance

import (
	"context"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// bearerTransport sends one API key with every request of an MCP client.
type bearerTransport struct{ key string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

// connectMCPOverHTTP connects an MCP client to POST /mcp of the running API
// with only the given API key.
func connectMCPOverHTTP(t *testing.T, key string) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	transport := &mcp.StreamableClientTransport{Endpoint: os.Getenv("QUIVR_TEST_URL") + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{key}}, DisableStandaloneSSE: true}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "acceptance", Version: "v0"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connect to POST /mcp: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// TestCLIMCPServedOverHTTP drives the read tools through POST /mcp of the
// public API as two agents would, each with its own key: a key sees, finds and
// reads its own Corpus with citable provenance, another key's Corpus is refused
// and not listed, and no tool that changes data is offered.
func TestCLIMCPServedOverHTTP(t *testing.T) {
	if os.Getenv("QUIVR_TEST_URL") == "" {
		t.Skip("make verify")
	}
	admin := os.Getenv("QUIVR_TEST_ADMIN")
	run := monitoringRun()
	c := request(t, "POST", "/v0/corpora", admin, map[string]any{"name": "MCP over HTTP", "idempotency_key": "mcp-http-corpus-" + run}, 201)["corpus_id"].(string)
	r := request(t, "POST", "/v0/records", admin, inlineCommand(c, "mcp-http-first-"+run, "lagoon", "Tidal lagoon 🌊 surveys\nThe glacier meltwater feeds the valley river."), 202)
	r = awaitReceipt(t, r["receipt_id"].(string))
	awaitSearchable(t, r)

	agent := connectMCPOverHTTP(t, admin)
	names, tools := toolNames(t, agent)
	for _, tool := range tools {
		if !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %s is not declared read-only", tool.Name)
		}
	}
	if want := []string{"count_records", "facets", "list_corpora", "list_records", "list_search_profiles", "read_record", "search"}; !slices.Equal(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}
	if _, err := agent.CallTool(context.Background(), &mcp.CallToolParams{Name: "ingest_text", Arguments: map[string]any{"corpus_id": c, "record_key": "refused", "text": "refused"}}); err == nil {
		t.Fatal("ingest_text was accepted by the read endpoint")
	}

	var found struct {
		Items []mcpHit `json:"items"`
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		decodeTool(t, agent, "search", map[string]any{"query": "glacier meltwater", "corpus_ids": []string{c}, "mode": "lexical"}, &found)
		if len(found.Items) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("searchable text never returned by the search tool over HTTP")
		}
		time.Sleep(200 * time.Millisecond)
	}
	hit := found.Items[0]
	if hit.RecordID != r["record_id"] || hit.VersionID != r["version_id"] || !strings.Contains(hit.Excerpt.Text, "glacier meltwater") {
		t.Fatalf("hit %+v, want record %v version %v with the query in its excerpt", hit, r["record_id"], r["version_id"])
	}
	var read mcpRecordRead
	decodeTool(t, agent, "read_record", map[string]any{"record_id": hit.RecordID, "version_id": hit.VersionID}, &read)
	if read.Record.RecordID != hit.RecordID || read.Version.VersionID != hit.VersionID {
		t.Fatalf("read_record returned record %s version %s", read.Record.RecordID, read.Version.VersionID)
	}

	// A key scoped to another Corpus never sees this one, and searching it is refused, not empty.
	scoped := connectMCPOverHTTP(t, os.Getenv("QUIVR_TEST_SCOPED"))
	var page struct {
		Items []struct {
			CorpusID string `json:"corpus_id"`
		} `json:"items"`
	}
	decodeTool(t, scoped, "list_corpora", nil, &page)
	if len(page.Items) != 1 || page.Items[0].CorpusID == c {
		t.Fatalf("scoped key lists %+v, want only its own Corpus", page.Items)
	}
	if out, isError := callTool(t, scoped, "search", map[string]any{"query": "glacier", "corpus_ids": []string{c}}); !isError || !strings.HasPrefix(out, "forbidden:") {
		t.Fatalf("scoped search outside its Corpus: error %v, %q", isError, out)
	}
	if out, isError := callTool(t, scoped, "read_record", map[string]any{"record_id": hit.RecordID}); !isError || strings.Contains(out, "glacier") {
		t.Fatalf("scoped read of another key's Record: error %v, %q", isError, out)
	}

	// A request without a valid key is refused before any tool runs.
	for _, key := range []string{"", "not-a-key"} {
		req, _ := http.NewRequest("POST", os.Getenv("QUIVR_TEST_URL")+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized || strings.Contains(string(body), `"tools"`) {
			t.Fatalf("key %q: status %d body %s, want 401 and no tools", key, res.StatusCode, body)
		}
	}
}
