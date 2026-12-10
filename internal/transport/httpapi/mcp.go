package httpapi

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/client"
	"github.com/The-Vibe-Company/quivr/internal/online"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpPath is the one address of the hosted MCP endpoint.
const mcpPath = "/mcp"

// mcpAPIBase is the placeholder address of the in-process API calls. Nothing
// dials it: the transport hands each request straight to the API handler.
const mcpAPIBase = "http://quivr.internal"

// Headers serveMCP sets on every MCP request, for the tool calls it carries
// and for nothing else. serveMCP overwrites them, so a caller cannot choose
// them, and neither is among the headers a call forwards.
const (
	// mcpRemoteHeader carries the peer address, for the access log of the calls.
	mcpRemoteHeader = "X-Quivr-Internal-Remote-Addr"
	// mcpCallHeader names the request in mcpEndpoint.calls.
	mcpCallHeader = "X-Quivr-Internal-Mcp-Call"
)

// mcpForwarded lists the only request headers a tool call passes to the API:
// the caller's own credential, the delegated visibility context and the
// correlation ID. Nothing else of the MCP request reaches a /v0 handler.
var mcpForwarded = []string{"Authorization", "X-Quivr-Actor", "X-Quivr-Principals", headerCorrelationID}

// mcpEndpoint is the hosted MCP endpoint of one functional API.
type mcpEndpoint struct {
	// strict keeps the SDK's DNS-rebinding defence: a request that arrives on a
	// loopback connection with a Host that is not loopback is refused.
	strict http.Handler
	// proxied serves a same-host reverse proxy that forwards the public Host. It
	// is reached only for a peer inside the trusted proxy networks and a Host
	// equal to the public one (see handler).
	proxied http.Handler
	// publicHost is the canonical host of public_url, or "" when none is set;
	// publicScheme is its scheme.
	publicHost, publicScheme string
	// calls holds the context of each request being served, by mcpCallHeader.
	calls sync.Map
}

// WithMCP serves the read profile of the Quivr MCP catalogue over Streamable
// HTTP at POST /mcp, on the functional listener only (the admin listener never
// serves it). The endpoint is stateless, answers JSON, holds no credential and
// offers no tool that changes data. Every tool call runs as the HTTP request
// that carried it: it is authorized by that request's own bearer key and, for
// a delegated key, its X-Quivr-Actor and X-Quivr-Principals headers, through
// the same handler as /v0, so the key's Corpora, the visibility rules, the
// audit log, the admission limits and the deadlines are those of the HTTP API,
// and the call ends with the request: its deadline, a disconnect or a cancel.
//
// publicURL is the deployment's public_url. A reverse proxy on the same host
// reaches the endpoint with the public Host only when it connects from a
// network of WithTrustedPushProxies and publicURL is set; otherwise the SDK
// refuses a non-loopback Host on a loopback connection.
func WithMCP(publicURL string) Option {
	return func(a *API) { a.mcpEnabled, a.mcpPublicURL = true, publicURL }
}

// newMCP builds the Streamable HTTP handlers over the read catalogue.
func (a *API) newMCP() (*mcpEndpoint, error) {
	server, err := online.NewReadMCPServer(a.mcpClient)
	if err != nil {
		return nil, err
	}
	e := &mcpEndpoint{}
	if a.mcpPublicURL != "" {
		u, err := url.Parse(a.mcpPublicURL)
		if err != nil || u.Host == "" {
			return nil, errors.New("mcp public URL is not an absolute URL")
		}
		e.publicHost, e.publicScheme = canonicalHost(u.Host, u.Scheme), u.Scheme
	}
	handler := func(proxied bool) http.Handler {
		return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
			// Under the newer protocol the SDK ties a call to its HTTP request. For
			// older ones it does not, and the call context comes from serveMCP.
			PropagateRequestCancellation: true,
			MaxRequestBodyBytes:          maxRequestBytes,
			DisableLocalhostProtection:   proxied,
		})
	}
	e.strict, e.proxied = handler(false), handler(true)
	return e, nil
}

// canonicalHost writes an authority (a Host header or the host of a URL) in one
// form, so that two spellings of one origin are equal: lower case, an IPv6
// literal always in brackets, and a port only when it is not the default of the
// scheme. A malformed authority (an IPv6 literal without brackets, or a colon
// with no port) is returned as written, which no well-formed one equals.
func canonicalHost(authority, scheme string) string {
	authority = strings.ToLower(authority)
	host, port, err := net.SplitHostPort(authority)
	if err != nil || port == "" {
		// No port, or malformed: as written. A bracketed literal or a name stays
		// as it is; an IPv6 literal without brackets matches nothing well formed.
		return authority
	}
	if port == map[string]string{"http": "80", "https": "443"}[scheme] {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port == "" {
		return host
	}
	return host + ":" + port
}

// mcpRoute picks the SDK handler for r and the origin a browser page must have
// to call it. The loopback Host check stays on unless the connection comes from
// a trusted proxy network and names exactly the public host: only the
// operator's own proxy can then be forwarding it, and the page's origin is the
// configured public one. Any other connection is plain HTTP on the request Host.
func (a *API) mcpRoute(e *mcpEndpoint, r *http.Request) (handler http.Handler, scheme, host string) {
	scheme = "http"
	if r.TLS != nil {
		scheme = "https"
	}
	direct := func() (http.Handler, string, string) { return e.strict, scheme, canonicalHost(r.Host, scheme) }
	if e.publicHost == "" || canonicalHost(r.Host, e.publicScheme) != e.publicHost {
		return direct()
	}
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	if ip, err := netip.ParseAddr(peer); err == nil && trustedPushPeer(ip, a.pushProxyCIDRs) {
		return e.proxied, e.publicScheme, e.publicHost
	}
	return direct()
}

// fetchSiteAllowed applies the Fetch Metadata rule of browsers' own CSRF
// defences: absent, same-origin or user-initiated (none) pass; same-site,
// cross-site and anything else do not.
func fetchSiteAllowed(values []string) bool {
	switch len(values) {
	case 0:
		return true
	case 1:
		return values[0] == "same-origin" || values[0] == "none"
	}
	return false
}

// sameOrigin reports whether every Origin header names exactly the given
// scheme, host and effective port. No Origin header is a native client and
// passes; more than one, a null origin or one with a path is refused. The
// default port of a scheme is the same as no port.
func sameOrigin(origins []string, scheme, host string) bool {
	switch len(origins) {
	case 0:
		return true
	case 1:
		u, err := url.Parse(origins[0])
		return err == nil && u.Scheme == scheme && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" && canonicalHost(u.Host, u.Scheme) == host
	}
	return false
}

// mcpExpired reports whether the request's deadline has passed. The aborted
// work has a timer of its own at the same instant and can end before the
// context reports it, so the clock decides too.
func mcpExpired(ctx context.Context) bool {
	due, ok := ctx.Deadline()
	return errors.Is(ctx.Err(), context.DeadlineExceeded) || ok && !time.Now().Before(due)
}

// mcpListenMethod is the one request that would switch the SDK to a
// server-sent stream despite JSON responses.
const mcpListenMethod = "subscriptions/listen"

// serveMCP serves one authenticated /mcp request, after the access pipeline
// has refused a missing or unknown key and, for a delegated key, a request
// without exactly one valid actor and principals header.
func (a *API) serveMCP(w http.ResponseWriter, r *http.Request) {
	e := a.mcp
	// One absolute deadline for the whole request, inside the server's write
	// timeout, started before anything is read: the body, the dispatch and the
	// tool calls all spend the same budget, however the protocol version treats
	// cancellation.
	deadline := a.mcpDeadline
	if deadline == 0 {
		deadline = batchTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), deadline)
	defer cancel()
	r = r.WithContext(ctx)

	// The endpoint answers POST and nothing else, whatever the SDK allows.
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, publicerr.MethodNotAllowed, nil)
		return
	}
	// A browser from another origin is refused before any tool runs: Fetch
	// Metadata must not say the request is cross-site, and an Origin must be the
	// exact origin Quivr serves. A request with neither is a native client. A
	// gateway that adds the caller's key must refuse such a request itself, first.
	handler, scheme, host := a.mcpRoute(e, r)
	if !fetchSiteAllowed(r.Header.Values("Sec-Fetch-Site")) || !sameOrigin(r.Header.Values("Origin"), scheme, host) {
		writeError(w, publicerr.Forbidden, nil)
		return
	}
	payload, ok := readPayload(w, r, maxRequestBytes)
	if !ok {
		return
	}
	// A slow body can spend the budget: then no tool starts.
	if mcpExpired(ctx) {
		writeError(w, publicerr.ContentUnavailable, nil)
		return
	}
	// One message per POST. Batches left the protocol in 2025-06-18, and each
	// would add unbounded calls and results to one request.
	if bytes.HasPrefix(bytes.TrimLeft(payload, " \t\r\n"), []byte("[")) {
		mcpRefuse(w, json.RawMessage("null"), -32600, "batches are not offered: send one JSON-RPC message per POST")
		return
	}
	if id, listen := listenRequest(payload); listen {
		mcpRefuse(w, id, -32601, "subscriptions are not offered: this endpoint answers each POST with one JSON response")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(payload))

	var token [16]byte
	_, _ = crand.Read(token[:])
	call := hex.EncodeToString(token[:])
	e.calls.Store(call, ctx)
	defer e.calls.Delete(call)

	// The tool calls are logged and audited as /v0 requests; they share this
	// request's correlation ID, which the access pipeline settled.
	r.Header = r.Header.Clone()
	r.Header.Set(headerCorrelationID, w.Header().Get(headerCorrelationID))
	r.Header.Set(mcpRemoteHeader, r.RemoteAddr)
	r.Header.Set(mcpCallHeader, call)

	// Once the deadline has passed the answer is always the same, whichever of
	// the SDK's wait and the aborted tool call ended first: a retryable 503. The
	// SDK's response is therefore held until it is known to be in time.
	held := &mcpResult{header: make(http.Header)}
	handler.ServeHTTP(held, r)
	if mcpExpired(ctx) {
		writeError(w, publicerr.ContentUnavailable, nil)
		return
	}
	held.copyTo(w)
}

// mcpRefuse answers a request the endpoint does not offer with a JSON-RPC error.
func mcpRefuse(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

// listenRequest reports whether a JSON-RPC message asks to listen for
// subscriptions, and the ID of that request.
func listenRequest(payload []byte) (json.RawMessage, bool) {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if json.Unmarshal(payload, &m) != nil || m.Method != mcpListenMethod {
		return nil, false
	}
	if len(m.ID) == 0 {
		return json.RawMessage("null"), true
	}
	return m.ID, true
}

// mcpClient binds one tool call to the API as the caller of the HTTP request
// that carried it, and for as long as that request lasts.
func (a *API) mcpClient(header http.Header) (*client.ClientWithResponses, string, error) {
	request, ok := a.mcp.calls.Load(header.Get(mcpCallHeader))
	if !ok {
		// The request is over, or this call did not come through serveMCP.
		return nil, "", &online.Failure{Exit: online.ExitInterrupted, Code: "interrupted", Message: "the request that carried this call has ended"}
	}
	forwarded := make(http.Header, len(mcpForwarded))
	for _, name := range mcpForwarded {
		if values, ok := header[name]; ok {
			forwarded[name] = slices.Clone(values)
		}
	}
	transport := mcpTransport{api: a, header: forwarded, remote: header.Get(mcpRemoteHeader), request: request.(context.Context)}
	cl, err := client.NewClientWithResponses(mcpAPIBase, client.WithHTTPClient(&http.Client{Transport: transport}))
	return cl, "the Quivr API", err
}

// mcpTransport runs a client request through the API's own handler, in this
// process, with the headers of the caller. The tools therefore use exactly the
// public API: its authentication, authorization, delegated visibility, audit,
// metrics and errors, with no second code path and no socket.
type mcpTransport struct {
	api    *API
	header http.Header
	remote string
	// request is the context of the HTTP request the call belongs to.
	request context.Context
}

// callContext returns the context the API call runs under. It holds no value of
// the MCP request, which the API call sets afresh, and ends with the request
// (its deadline, a disconnect) or with the SDK's own cancellation of the call.
func (t mcpTransport) callContext(tool context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	if deadline, ok := t.request.Deadline(); ok {
		ctx, cancel = context.WithDeadline(context.Background(), deadline)
	}
	stopRequest := context.AfterFunc(t.request, cancel)
	stopTool := context.AfterFunc(tool, cancel)
	return ctx, func() { stopRequest(); stopTool(); cancel() }
}

func (t mcpTransport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	ctx, cancel := t.callContext(req.Context())
	defer cancel()
	req = req.Clone(ctx)
	// The caller's headers replace whatever the client set; nothing else is kept
	// that could carry another identity.
	for _, name := range mcpForwarded {
		req.Header.Del(name)
	}
	for name, values := range t.header {
		req.Header[name] = slices.Clone(values)
	}
	if req.Body == nil {
		req.Body = http.NoBody
	}
	req.RemoteAddr = t.remote
	out := &mcpResult{header: make(http.Header)}
	// A tool call runs on a goroutine of the MCP SDK, where no net/http
	// recovery applies: a panic fails this call instead of the process. Never
	// log the panic value itself, which may quote content or credentials.
	defer func() {
		if rec := recover(); rec != nil {
			slog.ErrorContext(ctx, "mcp tool call panicked",
				"component", "mcp",
				"panic_type", fmt.Sprintf("%T", rec),
				"stack", string(debug.Stack()),
			)
			resp, err = nil, fmt.Errorf("the API failed while serving the call")
		}
	}()
	t.api.serveAccess(out, req)
	return out.response(req), nil
}

// mcpResult buffers the answer of an in-process API call.
type mcpResult struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (m *mcpResult) Header() http.Header { return m.header }

func (m *mcpResult) WriteHeader(status int) {
	if m.status == 0 && status >= 200 {
		m.status = status
	}
}

func (m *mcpResult) Write(p []byte) (int, error) {
	m.WriteHeader(http.StatusOK)
	return m.body.Write(p)
}

// Flush does nothing: the answer is held until it is complete.
func (m *mcpResult) Flush() {}

// copyTo sends the held answer.
func (m *mcpResult) copyTo(w http.ResponseWriter) {
	for name, values := range m.header {
		w.Header()[name] = values
	}
	if m.status == 0 {
		m.status = http.StatusOK
	}
	w.WriteHeader(m.status)
	_, _ = w.Write(m.body.Bytes())
}

func (m *mcpResult) response(req *http.Request) *http.Response {
	if m.status == 0 {
		m.status = http.StatusOK
	}
	return &http.Response{
		Status:        strconv.Itoa(m.status) + " " + http.StatusText(m.status),
		StatusCode:    m.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        m.header,
		Body:          io.NopCloser(&m.body),
		ContentLength: int64(m.body.Len()),
		Request:       req,
	}
}
