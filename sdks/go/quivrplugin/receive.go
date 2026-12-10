package quivrplugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Receiver is implemented by the connector of a kind that declares the push
// mode (Plugin API 0.5). The core owns the public webhook route of each
// Connector Instance and relays every request the source sends to it:
// Receive verifies it with the credential (a signature over the raw body,
// say), answers any challenge, and returns the items it carries. The core
// ingests the items, then answers the source with the Delivery's response.
//
// Map a delivered item exactly as Fetch maps the same source item (same
// Record Key and revision): an item seen by both paths then converges on the
// same Receipt.
type Receiver interface {
	Receive(ctx context.Context, req *ReceiveRequest) (*Delivery, error)
}

// ReceiveRequest is one relayed delivery.
type ReceiveRequest struct {
	InvocationID   string          `json:"invocation_id"`
	Contribution   string          `json:"contribution"`
	OrganizationID string          `json:"organization_id"`
	Configuration  json.RawMessage `json:"configuration"`
	Connector      Instance        `json:"connector"`
	Credential     Credential      `json:"credential"`
	// Checkpoint is the current Acquisition Checkpoint, read-only: a
	// delivery cannot move it, because pull runs own it.
	Checkpoint json.RawMessage `json:"checkpoint"`
	Now        time.Time       `json:"now"`
	ReadsToday int64           `json:"reads_today"`
	Request    RelayedRequest  `json:"request"`
	// Route and Body identify a secure API delivery (since 0.11).
	Route string          `json:"route,omitempty"`
	Body  json.RawMessage `json:"body,omitempty"`

	logger *slog.Logger
}

// DecodeCheckpoint unmarshals the checkpoint into v; it leaves v unchanged
// before the first pull run.
func (r *ReceiveRequest) DecodeCheckpoint(v any) error {
	if len(r.Checkpoint) == 0 || string(r.Checkpoint) == "null" {
		return nil
	}
	return json.Unmarshal(r.Checkpoint, v)
}

// Logger returns a logger that scrubs this request's credential values.
func (r *ReceiveRequest) Logger() *slog.Logger { return r.logger }

// RelayedRequest is the request the source sent, bounded by the core (a body
// of at most 1 MiB, at most 64 header names; no hop-by-hop headers, no Cookie).
type RelayedRequest struct {
	Path   string `json:"path,omitempty"`
	Method string `json:"method"`
	// Query is the raw query string, without the leading ?.
	Query string `json:"query"`
	// Headers are the header values by lowercase name.
	Headers map[string][]string `json:"headers"`
	// BodyBase64 carries the exact body bytes; use Body.
	BodyBase64 string `json:"body_base64"`

	body []byte
}

// Body is the exact body the source sent.
func (r *RelayedRequest) Body() []byte { return r.body }

// Header returns the first value of a header, whatever the case of name.
func (r *RelayedRequest) Header(name string) string {
	key := name
	for i := 0; i < len(name); i++ {
		if c := name[i]; (c >= 'A' && c <= 'Z') || c >= 0x80 {
			key = strings.ToLower(name)
			break
		}
	}
	if values := r.Headers[key]; len(values) > 0 {
		return values[0]
	}
	return ""
}

// QueryValues parses the query string.
func (r *RelayedRequest) QueryValues() url.Values {
	v, _ := url.ParseQuery(r.Query)
	return v
}

// Verdicts of a delivery.
const (
	VerdictAccepted = "accepted"
	VerdictRefused  = "refused"
)

// Delivery is the plugin's verdict on one relayed request and the answer the
// core returns to the source. Build it with Accept, Respond or Refuse.
type Delivery struct {
	Verdict string
	// Status, ContentType and Body are the answer to the source: 2xx when
	// accepted, 4xx when refused, a text body of at most 64 KiB.
	Status      int
	ContentType string
	Body        string
	// Items are ingested before the source is answered; only when accepted,
	// and without attachments.
	Items []Item
	// Reads counts the source resources the delivery stands for.
	Reads int64
}

// Accept accepts an authentic delivery with its items and answers 200.
func Accept(items ...Item) *Delivery {
	return &Delivery{Verdict: VerdictAccepted, Status: http.StatusOK, Items: items}
}

// Respond accepts an authentic request with no items and answers it with a
// body, for example the answer to a challenge.
func Respond(status int, contentType, body string) *Delivery {
	return &Delivery{Verdict: VerdictAccepted, Status: status, ContentType: contentType, Body: body}
}

// Refuse refuses a request that is not authentic or not for this instance:
// the core answers status (4xx) and changes nothing.
func Refuse(status int, reason string) *Delivery {
	return &Delivery{Verdict: VerdictRefused, Status: status, ContentType: "text/plain", Body: reason}
}

type deliveryJSON struct {
	Verdict  string `json:"verdict"`
	Response struct {
		Status      int    `json:"status"`
		ContentType string `json:"content_type,omitempty"`
		Body        string `json:"body,omitempty"`
	} `json:"response"`
	Items []Item `json:"items,omitempty"`
	Reads int64  `json:"reads,omitempty"`
}

// pushes reports whether a declared kind pushes.
func (p *Plugin) pushes() bool {
	if p.m.Connector == nil {
		return false
	}
	for _, kind := range p.m.Connector.Kinds {
		if kind.Pushes() {
			return true
		}
	}
	return false
}

func nextPathSegment(s string, at int) (segment string, next int, more bool) {
	if i := strings.IndexByte(s[at:], '/'); i >= 0 {
		return s[at : at+i], at + i + 1, true
	}
	return s[at:], len(s), false
}

// matchRoutePath matches a relative request path against a declared route.
// Template segments match one nonempty segment; dot segments are never valid
// even when a route uses a template there.
func matchRoutePath(pattern, path string) bool {
	patternAt, pathAt := 0, 0
	for {
		patternSegment, patternNext, patternMore := nextPathSegment(pattern, patternAt)
		pathSegment, pathNext, pathMore := nextPathSegment(path, pathAt)
		if pathSegment == "" || pathSegment == "." || pathSegment == ".." {
			return false
		}
		if patternSegment == "" || (patternSegment[0] != '{' && patternSegment != pathSegment) {
			return false
		}
		if !patternMore || !pathMore {
			return patternMore == pathMore
		}
		patternAt, pathAt = patternNext, pathNext
	}
}

// routeIndex is the immutable, first-wins index of one kind's declared
// routes, built once when the Plugin loads its manifest. It holds private
// copies of the declarations, so later mutation of the exported
// ConnectorAPI.Routes cannot leave it pointing at stale or reallocated
// elements, and it lives and dies with its Plugin.
type routeIndex map[string]*ConnectorAPIRoute

// newRouteIndex indexes api's routes by name. When names repeat, the first
// declaration wins, as the linear lookup it replaces did.
func newRouteIndex(api *ConnectorAPI) routeIndex {
	if api == nil {
		return nil
	}
	index := make(routeIndex, len(api.Routes))
	for i := range api.Routes {
		if _, seen := index[api.Routes[i].Name]; seen {
			continue
		}
		route := api.Routes[i]
		index[route.Name] = &route
	}
	return index
}

// declaredRoute finds a route by name with a first-wins linear scan; it is the
// fallback for a kind that has no prebuilt routeIndex.
func declaredRoute(api *ConnectorAPI, name string) *ConnectorAPIRoute {
	if api == nil {
		return nil
	}
	for i := range api.Routes {
		if api.Routes[i].Name == name {
			return &api.Routes[i]
		}
	}
	return nil
}

func (p *Plugin) validateDeclaredRoute(k *kind, req *ReceiveRequest) (*ConnectorAPIRoute, string, string) {
	return p.validateDeclaredRouteAPI(k, p.m.Connector.Kinds[req.Connector.Kind].API, req)
}

func (p *Plugin) validateDeclaredRouteAPI(k *kind, api *ConnectorAPI, req *ReceiveRequest) (*ConnectorAPIRoute, string, string) {
	if api == nil {
		// A legacy receiver may see route fields from older engine versions; keep
		// that path unchanged when the manifest has no secure API declaration.
		return nil, "", ""
	}
	var route *ConnectorAPIRoute
	if k != nil && k.routeIndex != nil {
		route = k.routeIndex[req.Route]
	} else {
		route = declaredRoute(api, req.Route)
	}
	if route == nil {
		return nil, "unknown_route", fmt.Sprintf("route %q is not declared for kind %q", req.Route, req.Connector.Kind)
	}
	if req.Request.Method != route.Method {
		return nil, "invalid_request", fmt.Sprintf("route %q accepts %s, not %s", route.Name, route.Method, req.Request.Method)
	}
	if !matchRoutePath(route.Path, req.Request.Path) {
		return nil, "invalid_request", fmt.Sprintf("request path %q does not match route %q", req.Request.Path, route.Path)
	}
	if schema := k.routeSchemas[route.Name]; schema != nil {
		body := req.Body
		if len(body) == 0 {
			body = json.RawMessage("null")
		}
		if err := validateWith(schema, body); err != nil {
			return nil, "invalid_request", fmt.Sprintf("route %q body %v", route.Name, err)
		}
	}
	return route, "", ""
}

func (p *Plugin) serveReceive(w http.ResponseWriter, r *http.Request) {
	var req ReceiveRequest
	k, credential := p.decode(w, r, "plugins/v0/connector-receive-request.schema.json", &req)
	if k == nil {
		return
	}
	declared := p.m.Connector.Kinds[req.Connector.Kind]
	if !declared.Pushes() {
		refuse(w, 400, "push_unsupported", fmt.Sprintf("kind %q does not declare the push mode", req.Connector.Kind), credential)
		return
	}
	if req.Request.BodyBase64 != "" {
		body, err := base64.StdEncoding.DecodeString(req.Request.BodyBase64)
		if err != nil {
			refuse(w, 400, "invalid_request", "request.body_base64 is not standard base64", credential)
			return
		}
		req.Request.body = body
	} else {
		// Match base64.StdEncoding.DecodeString(""): a non-nil empty body.
		req.Request.body = []byte{}
	}
	var receive func(context.Context, *ReceiveRequest) (*Delivery, error)
	if req.Route != "" && declared.API != nil {
		_, code, problem := p.validateDeclaredRouteAPI(k, declared.API, &req)
		if problem != "" {
			refuse(w, 400, code, problem, credential)
			return
		}
		receive = p.routes[req.Connector.Kind][req.Route]
	}
	if receive == nil {
		impl, ok := k.impl.(Receiver)
		if !ok {
			if req.Route != "" && declared.API != nil {
				refuse(w, 400, "push_unsupported", fmt.Sprintf("route %q has no registered handler", req.Route), credential)
				return
			}
			refuse(w, 400, "push_unsupported", fmt.Sprintf("kind %q does not have a Receive handler", req.Connector.Kind), credential)
			return
		}
		receive = impl.Receive
	}
	req.logger = p.requestLogger(r.Context(), credential, req.InvocationID)
	defer p.recoverPanic(w, req.logger)
	ctx, cancel := context.WithTimeout(r.Context(), p.m.timeoutDur)
	defer cancel()
	delivery, err := receive(ctx, &req)
	if err != nil {
		p.fail(w, req.logger, err, credential)
		return
	}
	out, problem := p.encodeDelivery(delivery)
	if problem != "" {
		req.logger.Error("the connector returned an invalid delivery", "problem", problem)
		writeJSON(w, 500, envelope{Code: "invalid_response", Message: truncate(credential.Redact(problem)), Retryable: false, Class: ClassSource})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(out)
}

// encodeDelivery encodes a delivery and checks it the way the engine will:
// the verdict against the status and items, no attachments, max_items, the
// response size and schema.
func (p *Plugin) encodeDelivery(d *Delivery) ([]byte, string) {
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
	size := 256 + len(d.Body)
	for i := range d.Items {
		item := &d.Items[i]
		if item.Content != nil && item.Content.Kind == "manifest" && len(item.Content.Parts) == 0 {
			return nil, fmt.Sprintf("item %q of a delivery has no Manifest Parts", item.RecordKey)
		}
		if len(item.Attachments) > 0 {
			return nil, fmt.Sprintf("item %q of a delivery carries attachments; a pull run returns them", item.RecordKey)
		}
		size += 48 + len(item.RecordKey) + len(item.Revision) + len(item.SourcePosition)
		if item.Content != nil {
			size += 40 + len(item.Content.Kind) + len(item.Content.Text)
			for j := range item.Content.Parts {
				part := &item.Content.Parts[j]
				size += 32 + len(part.Key) + len(part.ParentKey) + len(part.Role) + len(part.Content.Kind) + len(part.Content.Text)
			}
		}
	}
	out := deliveryJSON{Verdict: d.Verdict, Items: d.Items, Reads: d.Reads}
	out.Response.Status, out.Response.ContentType, out.Response.Body = d.Status, d.ContentType, d.Body
	var buf bytes.Buffer
	if p.m.maxBytes > 0 && size > p.m.maxBytes {
		size = p.m.maxBytes
	}
	buf.Grow(size)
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

// pushProblem checks a page's push status the way the engine will.
func (p *Plugin) pushProblem(s *PushStatus) string {
	switch {
	case s == nil:
		return ""
	case !p.pushes():
		return "a push status goes only in a plugin whose kinds declare the push mode"
	case s.State == PushFailed && (s.ErrorClass == "" || s.Code == ""):
		return "a failed push status carries ErrorClass and Code; use PushHasFailed"
	case s.State != PushFailed && s.ErrorClass != "":
		return "ErrorClass goes only with a failed push status"
	case s.State == PushActive && s.Code != "":
		return "an active push status carries no Code"
	case s.State != PushActive && s.PollIntervalSeconds != 0:
		return "PollIntervalSeconds goes only with an active push status"
	case s.PollIntervalSeconds != 0 && (s.PollIntervalSeconds < 60 || s.PollIntervalSeconds > 86400):
		return fmt.Sprintf("PollIntervalSeconds %d is outside 60–86400", s.PollIntervalSeconds)
	}
	return ""
}
