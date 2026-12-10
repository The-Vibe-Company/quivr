package online

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpUsage = "quivr mcp --profile read|ingest [--api-url <url>] [--api-key <key>]"

const mcpSummary = "Serve Quivr to an AI agent over MCP on stdin and stdout, with the tools of one profile."

// mcpConnectionHelp replaces the online exit codes: a failed API call is a
// tool error the agent sees, not the end of the process.
const mcpConnectionHelp = `This command needs a running Quivr server. It reads the server address from
` + EnvAPIURL + ` and the API key from ` + EnvAPIKey + `; --api-url and --api-key
override them. It talks to the server only through its public HTTP API, and
the API key decides which Corpora every tool may reach.

An MCP client starts it and speaks JSON-RPC on stdin and stdout; diagnostics go
to stderr. A refused or failed API call is returned to the agent as a tool
error carrying the public error code, such as forbidden or unreachable. When
stdin closes, it waits up to a minute to answer the requests already received,
then exits.

Exit codes:
  0  the client closed the connection, and every request was answered
  1  unexpected failure, or requests still unanswered a minute after stdin closed
  2  invalid arguments, or a missing or malformed API URL
  130  interrupted
`

var mcpCommand = Command{Name: "mcp", Usage: mcpUsage, Summary: mcpSummary, run: serveMCP}

// mcpCaller runs one tool call through the generated client and returns the
// JSON the agent receives, or a classified Failure.
type mcpCaller func(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error)

// mcpHandlers binds each catalogue tool to its implementation. Each one goes
// through the public API only; none withdraws, deletes or rebuilds anything.
var mcpHandlers = map[string]mcpCaller{
	"list_corpora":         listCorporaTool,
	"list_search_profiles": listSearchProfilesTool,
	"search":               searchTool,
	"facets":               facetsTool,
	"list_records":         listRecordsTool,
	"count_records":        countRecordsTool,
	"read_record":          readRecordTool,
	"ingest_text":          ingestTextTool,
	"read_receipt":         readReceiptTool,
}

func serveMCP(ctx context.Context, env Env, args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	var conn connection
	profileName := fs.String("profile", "", "tool profile to serve (required): "+mcpProfileNames())
	conn.register(fs)
	fs.Usage = func() {}
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(env.Stdout)
		fmt.Fprintf(env.Stdout, "usage: %s\n\n%s\n\nFlags:\n", mcpUsage, mcpSummary)
		fs.PrintDefaults()
		fmt.Fprintln(env.Stdout, "\nProfiles:")
		for _, p := range MCPProfiles {
			fmt.Fprintf(env.Stdout, "  %s  %s\n", p.Name, p.Summary)
			for _, t := range MCPToolsFor(p.Name) {
				fmt.Fprintf(env.Stdout, "    %s  %s\n", t.Name, t.Title)
			}
		}
		fmt.Fprintln(env.Stdout)
		fmt.Fprint(env.Stdout, mcpConnectionHelp)
		return ExitOK
	}
	if err != nil || fs.NArg() > 0 {
		fmt.Fprintf(env.Stderr, "usage: %s\nRun quivr mcp --help for details.\n", mcpUsage)
		return ExitUsage
	}
	profile, ok := LookupMCPProfile(*profileName)
	if !ok {
		fmt.Fprintf(env.Stderr, "quivr: mcp needs --profile %s\nusage: %s\n", mcpProfileNames(), mcpUsage)
		return ExitUsage
	}
	cl, base, err := conn.client(env)
	if err != nil {
		return report(env, err)
	}
	server, err := newMCPServer(profile, false, func(*mcp.CallToolRequest) (*client.ClientWithResponses, string, error) { return cl, base, nil })
	if err != nil {
		return report(env, err)
	}
	stdio := newMCPStdio(ctx, env.Stdin, env.Stdout)
	transport := &mcp.IOTransport{Reader: io.NopCloser(stdio), Writer: nopWriteCloser{stdio}}
	if err := server.Run(ctx, transport); err != nil {
		if ctx.Err() != nil {
			return ExitInterrupted
		}
		return report(env, err)
	}
	return ExitOK
}

// mcpBinding names the API connection one tool call runs through. The stdio
// server binds every call to the one connection its flags describe; a hosted
// endpoint binds each call to the caller of the HTTP request that carried it.
type mcpBinding func(*mcp.CallToolRequest) (*client.ClientWithResponses, string, error)

// MCPCallerBinding returns the API connection of one HTTP caller from the
// headers of its request. It must fail closed: an error refuses the call.
type MCPCallerBinding func(http.Header) (*client.ClientWithResponses, string, error)

// NewReadMCPServer returns the server of the read profile for a hosted
// endpoint. It carries the tools `quivr mcp --profile read` serves, and no
// other: ingestion is never reachable through it. Each tool call runs through
// the connection bind returns for the headers of the HTTP request that carried
// it, so one server holds no credential and serves any number of callers.
func NewReadMCPServer(bind MCPCallerBinding) (*mcp.Server, error) {
	profile, ok := LookupMCPProfile("read")
	if !ok {
		return nil, errors.New("mcp read profile is not declared")
	}
	return newMCPServer(profile, true, func(req *mcp.CallToolRequest) (*client.ClientWithResponses, string, error) {
		if req == nil || req.Extra == nil || req.Extra.Header == nil {
			return nil, "", &Failure{Exit: ExitInvalid, Code: "invalid_api_key", Message: "the call carries no HTTP request headers"}
		}
		return bind(req.Extra.Header)
	})
}

// newMCPServer registers the profile's catalogue tools on an MCP server. A
// hosted server answers each request on its own, so it advertises no
// tool-list-change notifications: its catalogue is fixed and nothing could
// carry them.
func newMCPServer(profile MCPProfile, hosted bool, bind mcpBinding) (*mcp.Server, error) {
	options := &mcp.ServerOptions{Instructions: profile.Instructions}
	if hosted {
		options.Capabilities = &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "quivr", Title: "Quivr", Version: buildVersion()}, options)
	for _, tool := range MCPToolsFor(profile.Name) {
		call, ok := mcpHandlers[tool.Name]
		if !ok {
			return nil, fmt.Errorf("mcp tool %s has no implementation", tool.Name)
		}
		if profile.Name == "read" && !tool.ReadOnly {
			return nil, fmt.Errorf("mcp tool %s is not read-only and cannot join the read profile", tool.Name)
		}
		// No catalogue tool is destructive, and none reaches outside Quivr.
		notDestructive, closedWorld := false, false
		t := &mcp.Tool{
			Name:        tool.Name,
			Title:       tool.Title,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
			Annotations: &mcp.ToolAnnotations{
				Title:           tool.Title,
				ReadOnlyHint:    tool.ReadOnly,
				IdempotentHint:  tool.Idempotent,
				DestructiveHint: &notDestructive,
				OpenWorldHint:   &closedWorld,
			},
		}
		mcp.AddTool(server, t, func(ctx context.Context, req *mcp.CallToolRequest, args json.RawMessage) (*mcp.CallToolResult, any, error) {
			cl, base, err := bind(req)
			if err != nil {
				return toolFailure(err), nil, nil
			}
			// The SDK has validated args against the catalogue schema. The result
			// is the public API JSON unchanged, as structured and text content.
			out, err := call(ctx, cl, base, args)
			if err != nil {
				return toolFailure(err), nil, nil
			}
			return nil, out, nil
		})
	}
	return server, nil
}

// toolFailure reports a failed call to the agent as a tool error, with the
// public error code and hint, so it can correct the call instead of guessing.
func toolFailure(err error) *mcp.CallToolResult {
	var f *Failure
	if !errors.As(err, &f) {
		f = &Failure{Exit: ExitFailed, Message: err.Error()}
	}
	text := f.Error()
	if f.Hint != "" {
		text += "\n" + f.Hint
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func listCorporaTool(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error) {
	var in struct {
		PageCursor *string `json:"page_cursor"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	var page client.CorpusPage
	resp, err := cl.ListCorpora(ctx, &client.ListCorporaParams{PageCursor: in.PageCursor})
	raw, err := decode(ctx, base, resp, err, &page)
	return json.RawMessage(raw), err
}

func listSearchProfilesTool(ctx context.Context, cl *client.ClientWithResponses, base string, _ json.RawMessage) (any, error) {
	var list client.SearchProfileList
	resp, err := cl.ListSearchProfiles(ctx)
	raw, err := decode(ctx, base, resp, err, &list)
	return json.RawMessage(raw), err
}

// lowConfidenceMarker is the stable suffix a retrieval plugin appends to the
// explanation of every hit of a page it abstained on.
const lowConfidenceMarker = " [newsroom:low_confidence=abstained]"

func searchTool(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error) {
	var body client.SearchRequest
	if err := json.Unmarshal(args, &body); err != nil {
		return nil, err
	}
	var result client.SearchResponse
	resp, err := cl.SearchRecords(ctx, body)
	raw, err := decode(ctx, base, resp, err, &result)
	if err != nil {
		return nil, err
	}
	return promoteSearchSignals(raw)
}

// promoteSearchSignals returns the search response with its three signals as
// explicit top-level fields, always present, so an agent never has to infer
// them from an absent key or a suffix of free text: low_confidence (a hit's
// explanation carried the abstention marker, which is removed and replaced by
// low_confidence: true on that hit), degraded (retrieval_profile.degraded) and
// excluded_corpora. Everything else is the public response unchanged.
func promoteSearchSignals(raw []byte) (any, error) {
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(out["items"], &items); err != nil {
		return nil, err
	}
	lowConfidence := false
	for _, item := range items {
		var explanation string
		if json.Unmarshal(item["explanation"], &explanation) != nil || !strings.HasSuffix(explanation, lowConfidenceMarker) {
			continue
		}
		lowConfidence = true
		item["low_confidence"] = json.RawMessage("true")
		if explanation = strings.TrimSuffix(explanation, lowConfidenceMarker); explanation == "" {
			delete(item, "explanation")
		} else {
			item["explanation"], _ = json.Marshal(explanation)
		}
	}
	var profile struct {
		Degraded json.RawMessage `json:"degraded"`
	}
	_ = json.Unmarshal(out["retrieval_profile"], &profile)
	out["items"], _ = json.Marshal(items)
	out["low_confidence"], _ = json.Marshal(lowConfidence)
	out["degraded"] = emptyArrayIfNull(profile.Degraded)
	out["excluded_corpora"] = emptyArrayIfNull(out["excluded_corpora"])
	return out, nil
}

func emptyArrayIfNull(v json.RawMessage) json.RawMessage {
	if len(v) == 0 || string(v) == "null" {
		return json.RawMessage("[]")
	}
	return v
}

func facetsTool(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error) {
	var body client.FacetRequest
	if err := json.Unmarshal(args, &body); err != nil {
		return nil, err
	}
	var result client.FacetResponse
	resp, err := cl.CountFacets(ctx, body)
	raw, err := decode(ctx, base, resp, err, &result)
	return json.RawMessage(raw), err
}

func listRecordsTool(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error) {
	var in struct {
		CorpusID       *string                        `json:"corpus_id"`
		CorpusIDs      *[]string                      `json:"corpus_ids"`
		Metadata       json.RawMessage                `json:"metadata"`
		Modality       *client.Modality               `json:"modality"`
		Order          *client.ListRecordsParamsOrder `json:"order"`
		AcceptedAfter  *time.Time                     `json:"accepted_after"`
		AcceptedBefore *time.Time                     `json:"accepted_before"`
		PageCursor     *string                        `json:"page_cursor"`
		Limit          *int                           `json:"limit"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	params := client.ListRecordsParams{CorpusId: in.CorpusID, CorpusIds: in.CorpusIDs, Modality: in.Modality, Order: in.Order,
		AcceptedAfter: in.AcceptedAfter, AcceptedBefore: in.AcceptedBefore, PageCursor: in.PageCursor, Limit: in.Limit}
	if len(in.Metadata) > 0 {
		// The HTTP API takes the predicates as one JSON-encoded query parameter.
		metadata := string(in.Metadata)
		params.Metadata = &metadata
	}
	var page client.RecordPage
	resp, err := cl.ListRecords(ctx, &params)
	raw, err := decode(ctx, base, resp, err, &page)
	return json.RawMessage(raw), err
}

func countRecordsTool(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error) {
	var in struct {
		CorpusID       string     `json:"corpus_id"`
		AcceptedAfter  *time.Time `json:"accepted_after"`
		AcceptedBefore *time.Time `json:"accepted_before"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	var count client.RecordCount
	resp, err := cl.CountRecords(ctx, &client.CountRecordsParams{CorpusId: in.CorpusID, AcceptedAfter: in.AcceptedAfter, AcceptedBefore: in.AcceptedBefore})
	raw, err := decode(ctx, base, resp, err, &count)
	return json.RawMessage(raw), err
}

func readRecordTool(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error) {
	var in struct {
		RecordID          string   `json:"record_id"`
		VersionID         string   `json:"version_id"`
		PartKeys          []string `json:"part_keys"`
		Offset            *int     `json:"offset"`
		AroundOffset      *int     `json:"around_offset"`
		MaxChars          *int     `json:"max_chars"`
		IncludeExtensions *bool    `json:"include_extensions"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	window := in.PartKeys != nil || in.Offset != nil || in.AroundOffset != nil || in.MaxChars != nil || in.IncludeExtensions != nil
	if window {
		if err := checkWindow(in.Offset, in.AroundOffset, in.MaxChars); err != nil {
			return nil, err
		}
	}
	var record client.Record
	resp, err := cl.GetRecord(ctx, in.RecordID)
	rawRecord, err := decode(ctx, base, resp, err, &record)
	if err != nil {
		return nil, err
	}
	versionID := in.VersionID
	if versionID == "" {
		if record.CurrentVersionId == nil {
			return nil, &Failure{Exit: ExitInvalid, Code: "no_current_version", Message: "the Record has no current Version", Hint: "it is withdrawn or not yet published; pass the version_id of a search hit to read that Version"}
		}
		versionID = *record.CurrentVersionId
	}
	var version client.Version
	resp, err = cl.GetVersion(ctx, in.RecordID, versionID)
	rawVersion, err := decode(ctx, base, resp, err, &version)
	if err != nil {
		return nil, err
	}
	if !window {
		return map[string]json.RawMessage{"record": rawRecord, "version": rawVersion}, nil
	}
	w := textWindow{PartKeys: in.PartKeys, Offset: in.Offset, Around: in.AroundOffset, MaxChars: defaultWindowChars, Extensions: in.IncludeExtensions != nil && *in.IncludeExtensions}
	if in.MaxChars != nil {
		w.MaxChars = *in.MaxChars
	}
	cut, err := w.apply(rawVersion)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"record":     json.RawMessage(rawRecord),
		"version":    cut,
		"withdrawn":  record.Withdrawn,
		"is_current": record.CurrentVersionId != nil && *record.CurrentVersionId == versionID,
	}, nil
}

// defaultWindowChars and maxWindowChars bound the text a windowed read_record
// returns per Part, in Unicode code points.
const (
	defaultWindowChars = 12000
	maxWindowChars     = 100000
)

func invalidWindow(message, hint string) error {
	return &Failure{Exit: ExitInvalid, Code: "invalid_window", Message: message, Hint: hint}
}

func checkWindow(offset, around, maxChars *int) error {
	switch {
	case offset != nil && around != nil:
		return invalidWindow("offset and around_offset are both set", "pass one: offset starts the window there, around_offset centres it")
	case offset != nil && *offset < 0, around != nil && *around < 0:
		return invalidWindow("offsets count code points from 0 and cannot be negative", "pass a code point offset such as a search hit's excerpt.start")
	case maxChars != nil && (*maxChars < 1 || *maxChars > maxWindowChars):
		return invalidWindow(fmt.Sprintf("max_chars must be between 1 and %d", maxWindowChars), "ask for a smaller window and call again with offset to continue")
	}
	return nil
}

// textWindow cuts the text of a Version's Parts to a window of Unicode code
// points. It slices []rune, never bytes, so a window never splits an accented
// letter or an emoji, and its offsets are those of search excerpts.
type textWindow struct {
	PartKeys   []string
	Offset     *int
	Around     *int
	MaxChars   int
	Extensions bool
}

// bounds returns [start, end) of the window in a text of total code points.
func (w textWindow) bounds(total int) (int, int) {
	start := 0
	switch {
	case w.Offset != nil:
		start = *w.Offset
	case w.Around != nil:
		start = *w.Around - w.MaxChars/2
	}
	if w.Around != nil {
		// A window centred near the end shifts back so it still holds MaxChars.
		start = min(start, total-w.MaxChars)
	}
	start = min(max(start, 0), total)
	return start, min(start+w.MaxChars, total)
}

// apply returns the Version with each selected text Part cut to the window and
// annotated with window_start, window_end, total_codepoints and has_more.
// Blob Parts have no text and pass unchanged. Without Extensions, the
// extensions of the Version and its Parts are dropped.
func (w textWindow) apply(rawVersion []byte) (map[string]json.RawMessage, error) {
	var version map[string]json.RawMessage
	var manifest map[string]json.RawMessage
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(rawVersion, &version); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(version["manifest"], &manifest); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(manifest["parts"], &parts); err != nil {
		return nil, err
	}
	want, missing := map[string]bool{}, map[string]bool{}
	for _, k := range w.PartKeys {
		want[k], missing[k] = true, true
	}
	kept := make([]map[string]json.RawMessage, 0, len(parts))
	for _, part := range parts {
		var key string
		if err := json.Unmarshal(part["key"], &key); err != nil {
			return nil, err
		}
		if len(want) > 0 && !want[key] {
			continue
		}
		delete(missing, key)
		if !w.Extensions {
			delete(part, "extensions")
		}
		var content map[string]json.RawMessage
		var text string
		if json.Unmarshal(part["content"], &content) == nil && json.Unmarshal(content["text"], &text) == nil {
			runes := []rune(text)
			start, end := w.bounds(len(runes))
			content["text"], _ = json.Marshal(string(runes[start:end]))
			part["content"], _ = json.Marshal(content)
			part["window_start"], _ = json.Marshal(start)
			part["window_end"], _ = json.Marshal(end)
			part["total_codepoints"], _ = json.Marshal(len(runes))
			part["has_more"], _ = json.Marshal(end < len(runes))
		}
		kept = append(kept, part)
	}
	if len(missing) > 0 {
		keys := make([]string, 0, len(missing))
		for k := range missing {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		return nil, invalidWindow("the Version has no Part "+strings.Join(keys, ", "), "version.manifest.parts of a read without part_keys lists the Part keys; a search hit's part_key names one")
	}
	if !w.Extensions {
		delete(version, "extensions")
	}
	manifest["parts"], _ = json.Marshal(kept)
	version["manifest"], _ = json.Marshal(manifest)
	return version, nil
}

// mcpNamespace is the source namespace of text an agent ingests without naming one.
const mcpNamespace = "mcp"

func ingestTextTool(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error) {
	var in struct {
		CorpusID       string `json:"corpus_id"`
		RecordKey      string `json:"record_key"`
		Text           string `json:"text"`
		Namespace      string `json:"namespace"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	if in.Namespace == "" {
		in.Namespace = mcpNamespace
	}
	var content client.IngestCommand_Content
	if err := content.FromTextContent(client.TextContent{Kind: client.Text, Text: in.Text}); err != nil {
		return nil, err
	}
	body := client.IngestCommand{
		IdempotencyKey: in.IdempotencyKey,
		Source:         client.SourceIdentity{CorpusId: in.CorpusID, Namespace: in.Namespace, RecordKey: in.RecordKey},
		Content:        content,
	}
	if in.IdempotencyKey != "" {
		raw, _, err := ingest(ctx, cl, base, body)
		return json.RawMessage(raw), err
	}
	// A derived key replays the Receipt of the same arguments. When that Receipt
	// created a Version the Record has since left (text A, then B, then A again),
	// the call means "make this text current again": it chains a new key from the
	// superseded Version, so the text is ingested anew and a retry of this call
	// still follows the same chain to the same Receipt.
	body.IdempotencyKey = ingestIdempotencyKey(in.CorpusID, in.Namespace, in.RecordKey, in.Text)
	for hop := 0; ; hop++ {
		raw, receipt, err := ingest(ctx, cl, base, body)
		if err != nil || !superseded(receipt) {
			return json.RawMessage(raw), err
		}
		if hop == maxIngestHops {
			return nil, &Failure{Exit: ExitInvalid, Code: "conflict", Message: "this text went back and forth too often on this record_key to derive a retry key", Hint: "pass your own idempotency_key"}
		}
		body.IdempotencyKey = ingestIdempotencyKey(body.IdempotencyKey, *receipt.VersionId)
	}
}

// maxIngestHops bounds how many superseded Receipts one ingest_text call follows.
const maxIngestHops = 16

func ingest(ctx context.Context, cl *client.ClientWithResponses, base string, body client.IngestCommand) ([]byte, client.Receipt, error) {
	var receipt client.Receipt
	resp, err := cl.IngestRecord(ctx, body)
	raw, err := decode(ctx, base, resp, err, &receipt)
	return raw, receipt, err
}

// superseded reports a replayed Receipt whose Version became retrieval ready
// but is not the Record's current one: another text replaced it. A Version still
// building its baseline is not current yet either, and is not superseded.
func superseded(r client.Receipt) bool {
	return r.State == "resolved" && r.Outcome != nil && (*r.Outcome == "created" || *r.Outcome == "duplicate") &&
		r.VersionId != nil && r.Availability != nil && r.Availability.State == "retrieval_ready" && !r.Availability.IsCurrent
}

// ingestIdempotencyKey derives the retry key of an ingest_text call from its
// arguments, so an agent repeating the same call replays the same Receipt.
// Each field is length-prefixed so no two argument sets share a digest input.
func ingestIdempotencyKey(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:%s", len(f), f)
	}
	return "mcp-ingest-" + hex.EncodeToString(h.Sum(nil))
}

func readReceiptTool(ctx context.Context, cl *client.ClientWithResponses, base string, args json.RawMessage) (any, error) {
	var in struct {
		ReceiptID string `json:"receipt_id"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, err
	}
	var receipt client.Receipt
	resp, err := cl.GetReceipt(ctx, in.ReceiptID)
	raw, err := decode(ctx, base, resp, err, &receipt)
	return json.RawMessage(raw), err
}

func mcpProfileNames() string {
	names := make([]string, len(MCPProfiles))
	for i, p := range MCPProfiles {
		names[i] = p.Name
	}
	return strings.Join(names, "|")
}

// buildVersion names the running binary to the agent: its module version when
// built from a tagged module, else its VCS revision.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return "devel"
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
