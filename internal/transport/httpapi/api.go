package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"math"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/audit"
	"github.com/The-Vibe-Company/quivr/internal/backfill"
	"github.com/The-Vibe-Company/quivr/internal/changes"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/The-Vibe-Company/quivr/internal/observability"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/quarantine"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	adminrouting "github.com/The-Vibe-Company/quivr/internal/routing"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
	"github.com/The-Vibe-Company/quivr/internal/transport/routing"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

type API struct {
	RoutingOperations *adminrouting.Service
	Queues            workqueue.Reader
	Audit             audit.Store
	auditReads        bool
	draining          func() bool
	processWork       context.Context
	router            *routing.Mux
	routes            http.Handler
	surface           routeSurface
	loadMetrics       *telemetry.LoadMetrics
	searchAdmission   *SearchAdmission
	ingestAdmission   *IngestAdmission
	facets            chan struct{}
	pushProxyCIDRs    []string
	Content           content.Service
	Retrieval         retrieval.Service
	// Spaces lists a Corpus's vector spaces; nil answers 404.
	Spaces     SpaceRegistry
	Uploads    uploads.Service
	Changes    changes.Service
	Visibility visibility.Store
	Monitoring monitoring.Service
	Operations operations.Service

	Service   corpus.Service
	Keys      map[string]corpus.Scope
	CursorKey []byte

	schemas    map[string]*jsonschema.Schema
	Connectors connectors.Service

	// Commands counts accepted durable commands; the zero value ignores them.
	Commands telemetry.Commands
	// Relay serves the public webhook routes of push Connector Instances.
	Relay *connectors.Relay
	// Plugins serves the operator routes of the plugin registry.
	Plugins registry.Service

	// Activity serves the operator reads of document activity.
	Activity content.Activities
	// Recorder counts searches; nil counts nothing.
	Recorder *observability.Recorder
	// Stats serves the admin stats reads; without a Store they answer 404.
	Stats observability.Reader
	// Backfills and Promotions serve the backfill and vector space promotion
	// commands; nil answers 404.
	Backfills  *backfill.Service
	Promotions *backfill.Promotions

	// Quarantine serves the quarantine listing and reprocess command; nil
	// answers 404.
	Quarantine *quarantine.Service

	// changePoll is how often an open change stream reads the journal again.
	changePoll time.Duration

	// mcpEnabled asks for POST /mcp (WithMCP); mcp serves it on the functional
	// listener and is nil elsewhere.
	mcpEnabled   bool
	mcpPublicURL string
	// mcpDeadline bounds one /mcp request; zero means batchTimeout.
	mcpDeadline time.Duration
	mcp         *mcpEndpoint
}

func New(store corpus.Store, contents content.Service, search retrieval.Service, uploadService uploads.Service, keys map[string]corpus.Scope, cursorKey []byte, options ...Option) (http.Handler, error) {
	a, err := buildAPI(store, contents, search, uploadService, keys, cursorKey, surfaceAll, options...)
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(a.serveAccess), nil
}

func buildAPI(store corpus.Store, contents content.Service, search retrieval.Service, uploadService uploads.Service, keys map[string]corpus.Scope, cursorKey []byte, surface routeSurface, options ...Option) (*API, error) {
	contract, err := loadContract()
	if err != nil {
		return nil, err
	}
	a := &API{facets: make(chan struct{}, maxConcurrentFacets), searchAdmission: NewSearchAdmission(SearchAdmissionConfig{}), ingestAdmission: NewIngestAdmission(IngestAdmissionConfig{}), schemas: contract.schemas, Retrieval: search, Content: contents, Uploads: uploadService, Service: corpus.Service{Store: store, Namespaces: contents.ExtensionDeclared}, Keys: keys, CursorKey: cursorKey, surface: surface}
	a.Content.Corpora = store
	for _, option := range options {
		option(a)
	}
	a.Changes.Corpora = store
	if a.Changes.Journal != nil {
		a.Changes, err = a.Changes.PrepareVisibilityCursors()
		if err != nil {
			return nil, err
		}
	}
	if surface == surfaceAdmin {
		// The internal admin listener never trusts forwarding headers.
		a.pushProxyCIDRs = nil
	}
	for _, raw := range a.pushProxyCIDRs {
		if _, err := netip.ParsePrefix(raw); err != nil {
			return nil, errors.New("trusted push proxies require CIDRs")
		}
	}
	var allow func(string) bool
	switch surface {
	case surfaceFunctional:
		allow = func(path string) bool { return !IsAdminPath(path) }
	case surfaceAdmin:
		allow = IsAdminPath
	}
	mux := routing.NewFiltered(a.routeFallback, allow)
	a.routes = transport.HandlerWithOptions(transport.NewStrictHandler(a, nil), transport.StdHTTPServerOptions{BaseRouter: mux})
	for alias, target := range contract.aliases {
		if err := mux.HandleAlias(alias, target); err != nil {
			return nil, err
		}
	}
	a.router = mux
	a.loadMetrics.RegisterRoutes(mux.Templates()...)
	if a.mcpEnabled && surface != surfaceAdmin {
		if a.mcp, err = a.newMCP(); err != nil {
			return nil, err
		}
		a.loadMetrics.RegisterRoutes(mcpPath)
	}
	if surface != surfaceAdmin {
		a.loadMetrics.BindSearchAdmission(a.searchAdmission.Stats)
	}
	return a, nil
}

const (
	// maxRequestBytes bounds one single-command request body.
	maxRequestBytes = 1 << 20
	// maxBatchBytes and maxBatchEntries bound one ingestion batch envelope.
	maxBatchBytes   = 10 << 20
	maxBatchEntries = 100
	requestTimeout  = 5 * time.Second
	// Leave response headroom within the server's 30 s write timeout.
	batchTimeout = 25 * time.Second
)

func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// pageLimit reads a list's optional limit parameter. Absent, it is def; any
// present value outside 1..max, the empty one included, is 422 invalid_limit
// on every route.
func pageLimit(w http.ResponseWriter, q url.Values, def, max int) (int, bool) {
	if !q.Has("limit") {
		return def, true
	}
	n, err := strconv.Atoi(q.Get("limit"))
	if err != nil || n < 1 || n > max {
		writeError(w, publicerr.InvalidLimit, nil)
		return 0, false
	}
	return n, true
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	if isWebhookRoute(r.URL.Path) || isConnectorAPIPath(r.URL.Path) {
		a.routes.ServeHTTP(w, r)
		return
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		writeError(w, publicerr.InvalidApiKey, nil)
		return
	}
	scope, ok := a.Keys[strings.TrimPrefix(auth, "Bearer ")]
	if !ok {
		writeError(w, publicerr.InvalidApiKey, nil)
		return
	}
	scope.Principals, _ = visibility.Principals(r.Context())
	r = r.WithContext(context.WithValue(r.Context(), scopeContextKey{}, scope))
	if a.mcp != nil && r.Pattern == mcpPath {
		a.serveMCP(w, r)
		return
	}
	// Streams and routed searches own their service deadlines.
	if r.Method == "GET" && r.URL.Path == "/v0/changes/stream" ||
		r.Method == "POST" && r.URL.Path == "/v0/search" && (a.Retrieval.Ranker != nil || a.Retrieval.ProfilesRouter != nil) {
		a.routes.ServeHTTP(w, r)
		return
	}
	timeout := requestTimeout
	if r.Method == "POST" && r.URL.Path == "/v0/facets" {
		timeout = facetTimeout
	}
	isBatch := r.Method == "POST" && r.URL.Path == "/v0/records/batch"
	if isBatch {
		timeout = batchTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	r = r.WithContext(ctx)
	if isBatch {
		deadline, _ := ctx.Deadline()
		_ = http.NewResponseController(w).SetReadDeadline(deadline)
	}
	a.routes.ServeHTTP(w, r)
}

// API implements every operation in the generated contract. Regeneration of a
// missing/renamed operation fails compilation rather than leaving a dead route.
var _ transport.StrictServerInterface = (*API)(nil)

type scopeContextKey struct{}

func requestScope(ctx context.Context) corpus.Scope {
	scope, _ := ctx.Value(scopeContextKey{}).(corpus.Scope)
	return scope
}

// Connector API authentication belongs to the declared plugin route. Malformed
// addresses in this namespace retain their public 404 before authentication.
func isConnectorAPIPath(path string) bool {
	const prefix = "/v0/connectors/"
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	rest := path[len(prefix):]
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		return false
	}
	after := rest[i+1:]
	return after == "api" || strings.HasPrefix(after, "api/")
}

func (a *API) create(w http.ResponseWriter, r *http.Request, s corpus.Scope) {
	var input transport.CorpusRequest
	c, conflict, err := a.Service.Create(r.Context(), s, corpus.CreateInput{}, func() (corpus.CreateInput, error) {
		raw, ok := decodeRequest(w, r, a.schemas["CorpusRequest"])
		if !ok {
			return corpus.CreateInput{}, errResponseWritten
		}
		data := raw.(map[string]any)
		if _, ok := data["retrieval"]; !ok {
			data["retrieval"] = map[string]any{}
		}
		canonical, err := json.Marshal(data)
		if err != nil {
			writeError(w, publicerr.InvalidSchema, nil)
			return corpus.CreateInput{}, errResponseWritten
		}
		if err := json.Unmarshal(canonical, &input); err != nil {
			writeError(w, publicerr.InvalidSchema, nil)
			return corpus.CreateInput{}, errResponseWritten
		}

		return corpus.CreateInput{Key: input.IdempotencyKey, Name: input.Name, Retrieval: data["retrieval"].(map[string]any)}, nil
	})
	if errors.Is(err, errResponseWritten) {
		return
	}
	if err != nil {
		writeError(w, err, publicerr.StorageUnavailable)
	} else if conflict {
		writeError(w, publicerr.IdempotencyConflict, nil)
	} else {
		send(w, 201, c)
	}
}

type cursor struct {
	After string `json:"after"`
	Scope string `json:"scope"`
}

const scopeHexDigits = "0123456789abcdef"

// invalidUTF8JSON caches the exact replacement bytes json.Marshal emits for an
// invalid UTF-8 byte (raw U+FFFD under Go 1.27 jsonv2, or `\ufffd` under
// legacy encoding/json) so scopeDigest stays byte-identical to json.Marshal.
var invalidUTF8JSON = func() string {
	b, _ := json.Marshal("\x80")
	return string(b[1 : len(b)-1])
}()

// scopeHasher streams canonical JSON bytes into SHA-256 without allocating an
// intermediate serialized slice. Scopes fitting in the stack buffer hash via
// sha256.Sum256 with zero hash-state heap allocations; larger scopes spill
// incrementally into a lazily initialized sha256.New() stream.
type scopeHasher struct {
	h     hash.Hash
	spill []byte
	n     int
	buf   [512]byte
}

func (w *scopeHasher) flush() {
	if w.n == 0 {
		return
	}
	if w.h == nil {
		w.h = sha256.New()
		w.spill = make([]byte, len(w.buf))
	}
	copy(w.spill, w.buf[:w.n])
	_, _ = w.h.Write(w.spill[:w.n])
	w.n = 0
}

func (w *scopeHasher) writeByte(b byte) {
	if w.n == len(w.buf) {
		w.flush()
	}
	w.buf[w.n] = b
	w.n++
}

func (w *scopeHasher) writeTwo(a, b byte) {
	if w.n+2 <= len(w.buf) {
		w.buf[w.n] = a
		w.buf[w.n+1] = b
		w.n += 2
		return
	}
	w.writeByte(a)
	w.writeByte(b)
}

func (w *scopeHasher) writeUnicodeEscape(b byte) {
	if w.n+6 <= len(w.buf) {
		w.buf[w.n] = '\\'
		w.buf[w.n+1] = 'u'
		w.buf[w.n+2] = '0'
		w.buf[w.n+3] = '0'
		w.buf[w.n+4] = scopeHexDigits[b>>4]
		w.buf[w.n+5] = scopeHexDigits[b&0xF]
		w.n += 6
		return
	}
	w.writeString(`\u00`)
	w.writeTwo(scopeHexDigits[b>>4], scopeHexDigits[b&0xF])
}

func (w *scopeHasher) writeString(s string) {
	if w.n+len(s) <= len(w.buf) {
		w.n += copy(w.buf[w.n:], s)
		return
	}
	for len(s) > 0 {
		if w.n == len(w.buf) {
			w.flush()
		}
		copied := copy(w.buf[w.n:], s)
		w.n += copied
		s = s[copied:]
	}
}

// writeJSONString emits the exact bytes encoding/json.Marshal writes for s
// (with default HTML escaping for <, >, &, control characters, U+2028/U+2029,
// and invalid UTF-8 replacement as \ufffd).
func (w *scopeHasher) writeJSONString(s string) {
	w.writeByte('"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if start < i {
				w.writeString(s[start:i])
			}
			switch b {
			case '\\', '"':
				w.writeTwo('\\', b)
			case '\b':
				w.writeTwo('\\', 'b')
			case '\f':
				w.writeTwo('\\', 'f')
			case '\n':
				w.writeTwo('\\', 'n')
			case '\r':
				w.writeTwo('\\', 'r')
			case '\t':
				w.writeTwo('\\', 't')
			default:
				w.writeUnicodeEscape(b)
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if start < i {
				w.writeString(s[start:i])
			}
			w.writeString(invalidUTF8JSON)
			i++
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				w.writeString(s[start:i])
			}
			if c == '\u2028' {
				w.writeString(`\u2028`)
			} else {
				w.writeString(`\u2029`)
			}
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		w.writeString(s[start:])
	}
	w.writeByte('"')
}

func (w *scopeHasher) writeJSONStringArray(items []string) {
	w.writeByte('[')
	for i, item := range items {
		if i > 0 {
			w.writeByte(',')
		}
		w.writeJSONString(item)
	}
	w.writeByte(']')
}

func (w *scopeHasher) writeSortedJSONStringArray(items []string) {
	if len(items) <= 1 || slices.IsSorted(items) {
		w.writeJSONStringArray(items)
		return
	}
	var stack [16]string
	var ordered []string
	if len(items) <= len(stack) {
		ordered = stack[:len(items)]
	} else {
		ordered = make([]string, len(items))
	}
	copy(ordered, items)
	slices.Sort(ordered)
	w.writeJSONStringArray(ordered)
}

func (w *scopeHasher) encodeSum() string {
	var enc [43]byte
	if w.h == nil {
		sum := sha256.Sum256(w.buf[:w.n])
		base64.RawURLEncoding.Encode(enc[:], sum[:])
		return string(enc[:])
	}
	w.flush()
	sum := w.h.Sum(w.spill[:0])
	base64.RawURLEncoding.Encode(enc[:], sum)
	return string(enc[:])
}

// scopeDigest hashes the authorization scope into a base64url SHA-256 token
// bound into signed page cursors. The byte stream matches json.Marshal(s) with
// ActorID and VisibilityMode cleared, sorted non-nil Actions and Corpora, plus
// json.Marshal(s.Principals) when non-nil, preserving cursor compatibility
// across rolling upgrades.
func scopeDigest(s corpus.Scope) string {
	var w scopeHasher
	w.writeString(`{"organization":`)
	w.writeJSONString(s.Organization)
	w.writeString(`,"actions":`)
	w.writeSortedJSONStringArray(s.Actions)
	w.writeString(`,"corpora":`)
	w.writeSortedJSONStringArray(s.Corpora)
	w.writeByte('}')
	if s.Principals != nil {
		w.writeJSONStringArray(s.Principals)
	}
	return w.encodeSum()
}

// Page cursor signing domains. Every token signed with CursorKey names its
// domain so one kind is never accepted in place of another; the Change Cursor
// uses its own "change-cursor" domain in internal/changes.
const (
	corpusPageDomain    = "corpus-page"
	recordPageDomain    = "record-page"
	connectorPageDomain = "connector-page"
	matchPageDomain     = "match-page"
	attemptPageDomain   = "attempt-page"
	// subscriptionPageDomain signs the Subscription listing by owner.
	subscriptionPageDomain = "subscription-page"
	// documentPageDomain signs the admin list of latest documents.
	documentPageDomain = "document-page"
	// quarantinePageDomain signs the admin list of quarantined Versions.
	quarantinePageDomain = "quarantine-page"
)

func (a *API) list(w http.ResponseWriter, r *http.Request, s corpus.Scope) {
	var limit int
	var ok bool
	var scope string
	items, err := a.listCorporaRequest(r.Context(), s, r, func() (string, int, error) {
		q := r.URL.Query()
		for k, v := range q {
			if (k != "limit" && k != "page_cursor" && k != "include_archived") || len(v) != 1 {
				writeError(w, publicerr.InvalidQuery, nil)
				return "", 0, errResponseWritten
			}
		}
		limit, ok = pageLimit(w, q, 100, 100)
		if !ok {
			return "", 0, errResponseWritten
		}
		after := ""
		scope = scopeDigest(s)
		if q.Get("include_archived") == "true" {
			scope += ":archived"
		}
		if q.Has("page_cursor") {
			var c cursor
			if a.decodePage(corpusPageDomain, q.Get("page_cursor"), &c) != nil || c.Scope != scope {
				writeError(w, publicerr.InvalidCursor, nil)
				return "", 0, errResponseWritten
			}
			after = c.After
		}

		return after, limit + 1, nil
	})
	if errors.Is(err, errResponseWritten) {
		return
	}
	if err != nil {
		writeError(w, err, publicerr.StorageUnavailable)
		return
	}
	page := map[string]any{"items": items}
	if len(items) > limit {
		page["items"] = items[:limit]
		page["next_page_cursor"] = a.encodePage(corpusPageDomain, cursor{items[limit-1].ID, scope})
	}
	send(w, 200, page)
}

// writeDecodeError preserves the preview deadline when decoding finishes late.
// Size and header errors keep their own precedence before JSON decoding.
func writeDecodeError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Method == "POST" && r.URL.Path == "/v0/subscription-previews" {
		deadline, hasDeadline := r.Context().Deadline()
		if errors.Is(r.Context().Err(), context.DeadlineExceeded) || hasDeadline && !time.Now().Before(deadline) {
			err = publicerr.PreviewDeadlineExceeded
		}
	}
	writeError(w, err, nil)
}

func decodeRequest(w http.ResponseWriter, r *http.Request, schema *jsonschema.Schema) (any, bool) {
	raw, _, ok := readJSON(w, r, maxRequestBytes)
	if !ok {
		return nil, false
	}
	if err := schema.Validate(raw); err != nil {
		writeError(w, publicerr.InvalidSchema, nil)
		return nil, false
	}
	return raw, true
}

func isJSONContentType(ct string) bool {
	if ct == "application/json" || ct == "application/json; charset=utf-8" {
		return true
	}
	if ct == "" {
		return false
	}
	media, _, err := mime.ParseMediaType(ct)
	return err == nil && media == "application/json"
}

func readAllSized(r io.Reader, size int) ([]byte, error) {
	b := make([]byte, 0, size)
	for {
		n, err := r.Read(b[len(b):cap(b)])
		b = b[:len(b)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return b, err
		}
		if len(b) == cap(b) {
			b = append(b, 0)[:len(b)]
		}
	}
}

// readPayload reads one bounded UTF-8 JSON request body without decoding it.
func readPayload(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	var ct string
	if vals := r.Header["Content-Type"]; len(vals) > 0 {
		ct = vals[0]
	}
	if !isJSONContentType(ct) {
		writeError(w, publicerr.UnsupportedMediaType, nil)
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	var payload []byte
	var err error
	if r.ContentLength > 0 && r.ContentLength <= limit && r.ContentLength < int64(math.MaxInt) {
		payload, err = readAllSized(r.Body, int(r.ContentLength)+1)
	} else {
		payload, err = io.ReadAll(r.Body)
	}
	if err != nil {
		var large *http.MaxBytesError
		deadline, hasDeadline := r.Context().Deadline()
		if errors.As(err, &large) {
			writeError(w, publicerr.RequestTooLarge, nil)
		} else if r.Method == "POST" && r.URL.Path == "/v0/records/batch" &&
			(r.Context().Err() != nil || hasDeadline && !time.Now().Before(deadline)) {
			// The connection's read deadline may fire before the context timer.
			writeError(w, publicerr.ContentUnavailable, nil)
		} else {
			writeDecodeError(w, r, publicerr.MalformedJson)
		}
		return nil, false
	}
	if !utf8.Valid(payload) {
		writeDecodeError(w, r, publicerr.MalformedJson)
		return nil, false
	}
	return payload, true
}

// readJSON reads one bounded UTF-8 JSON document without interpreting its
// shape, returning it decoded and as the raw payload.
func readJSON(w http.ResponseWriter, r *http.Request, limit int64) (any, []byte, bool) {
	payload, ok := readPayload(w, r, limit)
	if !ok {
		return nil, nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var raw any
	if err := decoder.Decode(&raw); err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			writeError(w, publicerr.RequestTooLarge, nil)
		} else {
			writeDecodeError(w, r, publicerr.MalformedJson)
		}
		return nil, nil, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeDecodeError(w, r, publicerr.MalformedJson)
		return nil, nil, false
	}
	return raw, payload, true
}
