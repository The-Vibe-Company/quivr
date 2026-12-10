package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"

	"github.com/The-Vibe-Company/quivr/client"
	"github.com/The-Vibe-Company/quivr/internal/online"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpPath is the one address of the hosted MCP endpoint.
const mcpPath = "/mcp"

// mcpAPIBase is the placeholder address of the in-process API calls. Nothing
// dials it: the transport hands each request straight to the API handler.
const mcpAPIBase = "http://quivr.internal"

// mcpRemoteHeader carries the peer address of the MCP request to the tool
// calls, for their access log only. serveMCP sets it on every request, so a
// caller cannot choose it, and it is not among the headers a call forwards.
const mcpRemoteHeader = "X-Quivr-Internal-Remote-Addr"

// mcpForwarded lists the only request headers a tool call passes to the API:
// the caller's own credential, the delegated visibility context and the
// correlation ID. Nothing else of the MCP request reaches a /v0 handler.
var mcpForwarded = []string{"Authorization", "X-Quivr-Actor", "X-Quivr-Principals", headerCorrelationID}

// WithMCP serves the read profile of the Quivr MCP catalogue over Streamable
// HTTP at POST /mcp, on the functional listener only (the admin listener never
// serves it). The endpoint is stateless, answers JSON, holds no credential and
// offers no tool that changes data. Every tool call runs as the HTTP request
// that carried it: it is authorized by that request's own bearer key and, for
// a delegated key, its X-Quivr-Actor and X-Quivr-Principals headers, through
// the same handler as /v0, so the key's Corpora, the visibility rules, the
// audit log, the admission limits and the deadlines are those of the HTTP API.
func WithMCP() Option { return func(a *API) { a.mcpEnabled = true } }

// newMCP builds the Streamable HTTP handler over the read catalogue.
func (a *API) newMCP() (http.Handler, error) {
	server, err := online.NewReadMCPServer(a.mcpClient)
	if err != nil {
		return nil, err
	}
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// A client that leaves cancels its tool calls under the newer protocol.
		// Under older ones serveMCP's deadline ends the wait for the answer, and
		// the API's own deadlines bound the calls.
		PropagateRequestCancellation: true,
		MaxRequestBodyBytes:          maxRequestBytes,
		// Every request needs its own bearer key and carries no ambient
		// credential, as on /v0, so a rebound host name gains nothing. The
		// check would refuse a proxy on the same host forwarding the public name.
		DisableLocalhostProtection: true,
	}), nil
}

// serveMCP serves one authenticated POST /mcp request, after the access
// pipeline has refused a missing or unknown key and, for a delegated key, a
// request without exactly one valid actor and principals header.
func (a *API) serveMCP(w http.ResponseWriter, r *http.Request) {
	// Stay inside the server's write timeout, as the batch routes do.
	ctx, cancel := context.WithTimeout(r.Context(), batchTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	// The tool calls are logged and audited as /v0 requests; they share this
	// request's correlation ID, which the access pipeline settled.
	r.Header = r.Header.Clone()
	r.Header.Set(headerCorrelationID, w.Header().Get(headerCorrelationID))
	r.Header.Set(mcpRemoteHeader, r.RemoteAddr)
	a.mcp.ServeHTTP(w, r)
}

// mcpClient binds one tool call to the API as the caller of the HTTP request
// that carried it.
func (a *API) mcpClient(header http.Header) (*client.ClientWithResponses, string, error) {
	forwarded := make(http.Header, len(mcpForwarded))
	for _, name := range mcpForwarded {
		if values, ok := header[name]; ok {
			forwarded[name] = slices.Clone(values)
		}
	}
	transport := mcpTransport{api: a, header: forwarded, remote: header.Get(mcpRemoteHeader)}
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
}

func (t mcpTransport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	req = req.Clone(req.Context())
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
			slog.ErrorContext(req.Context(), "mcp tool call panicked",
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
