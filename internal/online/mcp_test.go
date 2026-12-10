package online_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/online"
	"github.com/The-Vibe-Company/quivr/internal/testutil/apicontract"
)

// mcpAPI answers the public API calls the read tools make, with responses the
// published contract accepts, and keeps the requests it saw.
func mcpAPI(t *testing.T) (*httptest.Server, func(path string) string) {
	t.Helper()
	var mu sync.Mutex
	seen := map[string]string{}
	const text = "Café déjà vu 🌊 été 🌊"
	version := `{"version_id":"ver_1","record_id":"rec_1","availability":{"state":"retrieval_ready","is_current":true,"searchable":true},
		"manifest":{"kind":"manifest","parts":[{"key":"body","role":"body","content":{"kind":"text","text":"` + text + `"},"extensions":{"quivr.metadata":{"schema_version":"v0","data":{"language":"fr"}}}},{"key":"summary","role":"summary","content":{"kind":"text","text":"Résumé"}}]},
		"processing":{"state":"idle"},"relations":[]}`
	answers := map[string]string{
		"/v0/search/profiles":              `{"items":[{"name":"default","full_name":"core.retrieve/default","aliases":["default"],"provider":{"kind":"plugin"}}]}`,
		"/v0/facets":                       `{"items":[{"field":"metadata.published_at","buckets":[{"value":"2026-01-01T00:00:00Z","count":3}]}]}`,
		"/v0/records":                      `{"items":[{"record_id":"rec_1","source":{"corpus_id":"cor_1","namespace":"feed","record_key":"a"},"current_version_id":"ver_1","withdrawn":false}]}`,
		"/v0/records/count":                `{"count":42}`,
		"/v0/records/rec_1":                `{"record_id":"rec_1","source":{"corpus_id":"cor_1","namespace":"feed","record_key":"a"},"current_version_id":"ver_1","withdrawn":false}`,
		"/v0/records/rec_1/versions/ver_1": version,
		"/v0/search": `{"items":[
			{"rank":1,"record_id":"rec_1","version_id":"ver_1","part_key":"body","segment_id":"s1","segmentation_id":"g1","projection_generation_id":"p1","excerpt":{"text":"déjà","start":5,"end":9,"coordinate_system":"unicode_codepoint"},"availability":{"state":"retrieval_ready","is_current":true,"searchable":true},"explanation":"closest passage [newsroom:low_confidence=abstained]"},
			{"rank":2,"record_id":"rec_2","version_id":"ver_2","part_key":"body","segment_id":"s2","segmentation_id":"g1","projection_generation_id":"p1","excerpt":{"text":"vu","start":10,"end":12,"coordinate_system":"unicode_codepoint"},"availability":{"state":"retrieval_ready","is_current":true,"searchable":true},"explanation":" [newsroom:low_confidence=abstained]"}],
			"retrieval_profile":{"name":"core.retrieve/default","version":"plugin:core.retrieve@1/default","degraded":[{"reason":"vectors_unavailable","corpus_ids":["cor_1"]}]}}`,
	}
	s := httptest.NewServer(apicontract.Handler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen[r.URL.Path] = r.URL.RawQuery + string(body)
		mu.Unlock()
		answer, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, answer)
	})))
	t.Cleanup(s.Close)
	return s, func(path string) string {
		mu.Lock()
		defer mu.Unlock()
		return seen[path]
	}
}

// mcpSession pipes one JSON-RPC session into `quivr mcp` and returns what each
// tool call answered, in order, as its text and whether it is a tool error.
func mcpSession(t *testing.T, url, profile string, calls ...[2]any) (tools []string, texts []string, failed []bool) {
	t.Helper()
	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}
	for i, c := range calls {
		args, _ := json.Marshal(c[1])
		lines = append(lines, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, i+3, c[0], args))
	}
	var out, errw bytes.Buffer
	code := online.RunContext(context.Background(), "mcp", []string{"--profile", profile}, online.Env{
		Getenv: func(k string) string { return map[string]string{online.EnvAPIURL: url, online.EnvAPIKey: "key"}[k] },
		Stdin:  strings.NewReader(strings.Join(lines, "\n") + "\n"), Stdout: &out, Stderr: &errw,
	})
	if code != online.ExitOK {
		t.Fatalf("quivr mcp exit %d: %s", code, errw.String())
	}
	texts, failed = make([]string, len(calls)), make([]bool, len(calls))
	dec := json.NewDecoder(&out)
	for dec.More() {
		var answer struct {
			ID     int `json:"id"`
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := dec.Decode(&answer); err != nil {
			t.Fatal(err)
		}
		for _, tool := range answer.Result.Tools {
			tools = append(tools, tool.Name)
		}
		if answer.ID >= 3 && len(answer.Result.Content) == 1 {
			texts[answer.ID-3], failed[answer.ID-3] = answer.Result.Content[0].Text, answer.Result.IsError
		}
	}
	return tools, texts, failed
}

// Owns the read tools of the MCP catalogue at the stdio seam: the schema takes
// the full search filter and profile name and each tool reaches its public
// route with the arguments the agent gave; search promotes the low-confidence,
// degraded and excluded signals; read_record cuts text by Unicode code points;
// a December date bucket drills down as gte its start and lte one millisecond
// before the next, reaching the server with its millisecond bound intact.
func TestMCPReadToolsReachThePublicAPI(t *testing.T) {
	s, seen := mcpAPI(t)
	searchArgs := map[string]any{"query": "météo", "corpus_ids": []string{"cor_1"}, "profile": "core.retrieve/default", "include_media": true, "filter": map[string]any{
		"source_namespaces": []string{"feed"}, "modalities": []string{"text"}, "record_ids": []string{"rec_1"}, "version_ids": []string{"ver_1"},
		"metadata": []any{
			map[string]any{"field": "metadata.published_at", "gte": "2026-12-01T00:00:00.000Z", "lte": "2026-12-31T23:59:59.999Z"},
			map[string]any{"field": "metadata.persons", "any_of": []string{"Ada"}},
		}}}
	tools, texts, failed := mcpSession(t, s.URL, "read",
		[2]any{"list_search_profiles", map[string]any{}},
		[2]any{"search", searchArgs},
		[2]any{"facets", map[string]any{"corpus_ids": []string{"cor_1"}, "fields": []any{map[string]any{"field": "metadata.published_at", "interval": "month"}}, "accepted_after": "2026-01-01T00:00:00Z"}},
		[2]any{"list_records", map[string]any{"corpus_ids": []string{"cor_1", "cor_2"}, "order": "accepted_at_desc", "modality": "text", "metadata": []any{map[string]any{"field": "metadata.published_at", "gte": "2026-12-01T00:00:00.000Z", "lte": "2026-12-31T23:59:59.999Z"}}}},
		[2]any{"count_records", map[string]any{"corpus_id": "cor_1", "accepted_before": "2026-02-01T00:00:00Z"}},
		[2]any{"read_record", map[string]any{"record_id": "rec_1"}},
		[2]any{"read_record", map[string]any{"record_id": "rec_1", "part_keys": []string{"body"}, "offset": 5, "max_chars": 4}},
		[2]any{"read_record", map[string]any{"record_id": "rec_1", "part_keys": []string{"body"}, "around_offset": 11, "max_chars": 6, "include_extensions": true}},
		[2]any{"read_record", map[string]any{"record_id": "rec_1", "part_keys": []string{"body"}, "offset": 99}},
		[2]any{"read_record", map[string]any{"record_id": "rec_1", "part_keys": []string{"nope"}}},
		[2]any{"read_record", map[string]any{"record_id": "rec_1", "offset": 1, "around_offset": 2}},
	)
	if want := "count_records facets list_corpora list_records list_search_profiles read_record search"; strings.Join(slices.Sorted(slices.Values(tools)), " ") != want {
		t.Fatalf("read profile tools %v, want %s", tools, want)
	}
	for i, f := range failed {
		if f != (i >= 9) {
			t.Fatalf("call %d failed=%v: %s", i, f, texts[i])
		}
	}
	got := func(i int) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(texts[i]), &m); err != nil {
			t.Fatalf("call %d: %v\n%s", i, err, texts[i])
		}
		return m
	}

	// search forwards the whole filter and the full profile name, and surfaces the signals.
	var sent map[string]any
	_ = json.Unmarshal([]byte(seen("/v0/search")), &sent)
	filter := sent["filter"].(map[string]any)
	if sent["profile"] != "core.retrieve/default" || sent["include_media"] != true || len(filter) != 5 || len(filter["metadata"].([]any)) != 2 ||
		filter["metadata"].([]any)[0].(map[string]any)["gte"] != "2026-12-01T00:00:00Z" || filter["metadata"].([]any)[0].(map[string]any)["lte"] != "2026-12-31T23:59:59.999Z" {
		t.Errorf("search request %v", sent)
	}
	found := got(1)
	items := found["items"].([]any)
	first, second := items[0].(map[string]any), items[1].(map[string]any)
	if found["low_confidence"] != true || first["low_confidence"] != true || first["explanation"] != "closest passage" || second["low_confidence"] != true || second["explanation"] != nil {
		t.Errorf("low confidence not promoted: %s", texts[1])
	}
	if d := found["degraded"].([]any); len(d) != 1 || d[0].(map[string]any)["reason"] != "vectors_unavailable" || len(found["excluded_corpora"].([]any)) != 0 {
		t.Errorf("degraded %v excluded %v", found["degraded"], found["excluded_corpora"])
	}

	if q := seen("/v0/facets"); !strings.Contains(q, `"interval":"month"`) || !strings.Contains(q, `"accepted_after":"2026-01-01T00:00:00Z"`) {
		t.Errorf("facets request %s", q)
	}
	if q := seen("/v0/records"); !strings.Contains(q, "corpus_ids=cor_1,cor_2") || !strings.Contains(q, "order=accepted_at_desc") || !strings.Contains(q, "metadata=%5B%7B") || !strings.Contains(q, "2026-12-31T23%3A59%3A59.999Z") {
		t.Errorf("list_records query %s", q)
	}
	if q := seen("/v0/records/count"); !strings.Contains(q, "corpus_id=cor_1") || !strings.Contains(q, "accepted_before=2026-02-01T00%3A00%3A00Z") || got(4)["count"] != float64(42) {
		t.Errorf("count_records query %s", q)
	}

	// Without a window argument the whole Version comes back, as before.
	if full := got(5); full["is_current"] != nil || full["version"].(map[string]any)["manifest"].(map[string]any)["parts"].([]any)[0].(map[string]any)["extensions"] == nil {
		t.Errorf("read_record without window changed: %s", texts[5])
	}
	// Windows count code points: accents and non-BMP emoji stay whole.
	body := func(i int) map[string]any {
		return got(i)["version"].(map[string]any)["manifest"].(map[string]any)["parts"].([]any)[0].(map[string]any)
	}
	for _, c := range []struct {
		call             int
		text             string
		start, end, more float64
		extensions       bool
	}{
		{6, "déjà", 5, 9, 1, false},
		{7, "à vu 🌊", 8, 14, 1, true},
		{8, "", 20, 20, 0, false},
	} {
		part := body(c.call)
		content := part["content"].(map[string]any)["text"]
		if content != c.text || part["window_start"] != c.start || part["window_end"] != c.end || part["total_codepoints"] != float64(20) || (part["has_more"] == true) != (c.more == 1) || (part["extensions"] != nil) != c.extensions {
			t.Errorf("window %d = %v", c.call, part)
		}
	}
	if w := got(6); w["withdrawn"] != false || w["is_current"] != true || len(w["version"].(map[string]any)["manifest"].(map[string]any)["parts"].([]any)) != 1 || w["version"].(map[string]any)["extensions"] != nil {
		t.Errorf("window result %s", texts[6])
	}
	for _, i := range []int{9, 10} {
		if !strings.HasPrefix(texts[i], "invalid_window:") {
			t.Errorf("call %d error %q, want invalid_window", i, texts[i])
		}
	}
}
