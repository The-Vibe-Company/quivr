package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/online"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/testutil/apicontract"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
)

// wireFixture is read by the research agent's tests (quivr-search/tests): they
// replay it instead of inventing the engine's answers.
const wireFixture = "../../../quivr-search/tests/fixtures/mcp-wire.json"

// A neutral documentary text of several paragraphs. The third one holds a
// character outside the Basic Multilingual Plane, so its offsets differ in
// code points and in UTF-16 units, and the whole is longer than a bounded read.
var wireParagraphs = []string{
	"Chronique des travaux du quartier, première partie : le calendrier du chantier, les entreprises retenues et les réunions publiques prévues au printemps.",
	"Le conseil de quartier a examiné les plans, les accès provisoires et les déviations de circulation, puis il a demandé un point d’étape à chaque fin de trimestre.",
	"Le pont à haubans a ouvert le 3 mars 2025 🌉 après deux ans de chantier.",
	"Les riverains ont salué l’ouverture, tout en regrettant que l’éclairage des quais ne soit pas encore terminé, selon le compte rendu de la mairie.",
	"Deuxième partie : le bilan financier, les avenants signés en cours de chantier et la répartition des coûts entre les partenaires du projet.",
	"Troisième partie : les prochaines étapes, la réfection des quais, la plantation d’arbres et l’ouverture d’une piste cyclable le long de la rive.",
}

type wireHit struct {
	RecordID, VersionID, PartKey string
	Start, End                   int
	Text                         string
}

// Records, from the Go engine itself, what the research agent reads: one search
// hit through the MCP search tool and the bounded read_record that expands it.
// The search body is the public handler's own serializer over a hydrated hit;
// the read is the real POST /mcp endpoint over the real content store. Run with
// QUIVR_RECORD_MCP_WIRE=1 to rewrite the fixture after a deliberate wire change.
func TestMCPWireTheResearchAgentReads(t *testing.T) {
	text := strings.Join(wireParagraphs, "\n\n")
	hitText := wireParagraphs[2]
	start := utf8.RuneCountInString(text[:strings.Index(text, hitText)])
	end := start + utf8.RuneCountInString(hitText)
	if want := end - start; utf8.RuneCountInString(hitText) != want || len(hitText) == want {
		t.Fatalf("the hit paragraph must hold a multi-unit character")
	}
	hit := wireHit{RecordID: "rec_wire", VersionID: "ver_wire", PartKey: "body", Start: start, End: end, Text: hitText}

	// search: the real serializer, then the real MCP search tool over it.
	accepted := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	body, err := httpapi.SearchResponseJSON([]retrieval.Hit{{
		Hydrated: content.Hydrated{
			RecordID: hit.RecordID, VersionID: hit.VersionID, SegmentationID: "sgm_wire", GenerationID: "pg_wire",
			CorpusID: "corpus_a", Namespace: "feed", RecordKey: hit.RecordID, AcceptedAt: accepted,
			Title: "Chronique des travaux", CommonMetadata: json.RawMessage(`{"language":"fr","published_at":"2025-03-03T08:00:00Z","source":"chronique-locale"}`),
			Segment:      content.Segment{ID: "seg_wire", PartKey: hit.PartKey, Text: hit.Text, Start: hit.Start, End: hit.End},
			Availability: content.Availability{State: "retrieval_ready", Current: true, Searchable: true},
		},
		Explanation: "closest passage",
	}}, "core.retrieve/default", "plugin:core.retrieve@1/default")
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(apicontract.Handler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/search" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})))
	defer api.Close()
	search := toolOverStdio(t, api.URL, "search", map[string]any{"query": "pont à haubans", "corpus_ids": []string{"corpus_a"}, "mode": "hybrid", "limit": 8, "filter": map[string]any{"modalities": []string{"text", "audio"}}})

	// read_record, as the agent asks the engine: first a bounded window centred on the hit's start, then
	// the verifier's own window over what the agent offers (everything it read, as one window per Part).
	server := mcpServerReading(t, func(s *lookupStore) content.RecordReader {
		s.add(t, "corpus_a", hit.RecordID, hit.VersionID, text)
		return s
	})
	const window = 200
	read := func(args map[string]any) map[string]any {
		header, call := mcpToolRPC(legacyProtocol, "read_record", args)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res, err := http.DefaultClient.Do(mcpRequest(ctx, server, mcpAlice, "", header, call))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return map[string]any{"request": args, "response": json.RawMessage(toolResult(t, raw))}
	}
	reads := []any{
		read(map[string]any{"record_id": hit.RecordID, "version_id": hit.VersionID, "part_keys": []string{hit.PartKey}, "around_offset": hit.Start, "max_chars": window}),
		read(map[string]any{"record_id": hit.RecordID, "version_id": hit.VersionID, "part_keys": []string{hit.PartKey}, "offset": hit.Start - window/2, "max_chars": window}),
	}

	// The verifier first asks the public API whether each Record is current and not withdrawn.
	lookupRequest := map[string]any{"items": []any{map[string]any{"record_id": hit.RecordID, "version_id": hit.VersionID}}}
	lookupBody, _ := json.Marshal(lookupRequest)
	lookupReq, _ := http.NewRequest("POST", server.URL+"/v0/records/lookup", bytes.NewReader(lookupBody))
	lookupReq.Header.Set("Authorization", "Bearer "+mcpAlice)
	lookupReq.Header.Set("Content-Type", "application/json")
	lookupRes, err := http.DefaultClient.Do(lookupReq)
	if err != nil {
		t.Fatal(err)
	}
	defer lookupRes.Body.Close()
	lookupAnswer, _ := io.ReadAll(lookupRes.Body)
	if lookupRes.StatusCode != http.StatusOK {
		t.Fatalf("lookup answered %d: %s", lookupRes.StatusCode, lookupAnswer)
	}
	var lookupTidy bytes.Buffer
	if err := json.Indent(&lookupTidy, lookupAnswer, "  ", "  "); err != nil {
		t.Fatal(err)
	}

	recorded := map[string]any{
		"note":      "Recorded by TestMCPWireTheResearchAgentReads in internal/transport/httpapi; rewrite with QUIVR_RECORD_MCP_WIRE=1.",
		"corpus_id": "corpus_a",
		"hit":       map[string]any{"record_id": hit.RecordID, "version_id": hit.VersionID, "part_key": hit.PartKey, "start": hit.Start, "end": hit.End, "text": hit.Text},
		"part_text": text,
		"search":    json.RawMessage(search),
		"reads":     reads,
		"lookup":    map[string]any{"request": lookupRequest, "response": json.RawMessage(bytes.TrimSpace(lookupTidy.Bytes()))},
	}
	got, err := json.MarshalIndent(recorded, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if os.Getenv("QUIVR_RECORD_MCP_WIRE") != "" {
		if err := os.WriteFile(wireFixture, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(wireFixture)
	if err != nil {
		t.Fatalf("read %s: %v (record it with QUIVR_RECORD_MCP_WIRE=1)", wireFixture, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the MCP wire changed: the research agent's tests replay %s. Review the change for the agent, then rewrite it with QUIVR_RECORD_MCP_WIRE=1.\ngot:\n%s", wireFixture, got)
	}
}

// toolResult is the JSON a tool call answered, taken from the text of its content.
func toolResult(t *testing.T, rpc []byte) []byte {
	t.Helper()
	var answer struct {
		Result struct {
			Content []struct {
				Type, Text string
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rpc, &answer); err != nil || answer.Result.IsError || len(answer.Result.Content) != 1 || answer.Result.Content[0].Type != "text" {
		t.Fatalf("not a successful text tool result: %s (%v)", rpc, err)
	}
	var tidy bytes.Buffer
	if err := json.Indent(&tidy, []byte(answer.Result.Content[0].Text), "  ", "  "); err != nil {
		t.Fatalf("tool text is not JSON: %v", err)
	}
	return bytes.TrimSpace(tidy.Bytes())
}

// toolOverStdio runs one tool of `quivr mcp --profile read` against an API and returns its JSON result.
func toolOverStdio(t *testing.T, apiURL, tool string, args map[string]any) []byte {
	t.Helper()
	encoded, _ := json.Marshal(args)
	lines := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, encoded),
	}
	var out, errw bytes.Buffer
	code := online.RunContext(context.Background(), "mcp", []string{"--profile", "read"}, online.Env{
		Getenv: func(k string) string { return map[string]string{online.EnvAPIURL: apiURL, online.EnvAPIKey: "key"}[k] },
		Stdin:  strings.NewReader(strings.Join(lines, "\n") + "\n"), Stdout: &out, Stderr: &errw,
	})
	if code != online.ExitOK {
		t.Fatalf("quivr mcp exit %d: %s", code, errw.String())
	}
	dec := json.NewDecoder(&out)
	for dec.More() {
		var line json.RawMessage
		if err := dec.Decode(&line); err != nil {
			t.Fatal(err)
		}
		var id struct{ ID int }
		if json.Unmarshal(line, &id) == nil && id.ID == 2 {
			return toolResult(t, line)
		}
	}
	t.Fatalf("no answer to %s: %s", tool, out.String())
	return nil
}
