// Package quivrplugin serves all five Contributions of the Quivr Plugin Protocol v0.
// See the contract in contracts/plugins/v0/README.md and the guide in
// sdks/go/README.md.
package quivrplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go.opentelemetry.io/otel/trace"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Environment of the local run convention (quivr plugin dev and test).
const (
	EnvHost     = "QUIVR_PLUGIN_HOST"
	EnvPort     = "QUIVR_PLUGIN_PORT"
	EnvManifest = "QUIVR_PLUGIN_MANIFEST"
	EnvListenFD = "QUIVR_PLUGIN_LISTEN_FD"
)

// ManifestDigestHeader carries the sha256 digest of the plugin's manifest bytes
// on every /v0/* response for zero-RTT manifest pin verification.
const ManifestDigestHeader = "X-Quivr-Manifest-Digest"

// Default server timeouts for ServeAddr.
const (
	DefaultShutdownTimeout = 30 * time.Second
	DefaultIdleTimeout     = 120 * time.Second
)

// maxRequestBytes bounds a request body the SDK reads on non-retrieval routes.
// maxRetrievalRequestBytes accommodates deep multi-round candidate pools (up to 400 per leg).
const (
	maxRequestBytes          = 16 << 20
	maxRetrievalRequestBytes = 64 << 20
)

func requestLimit(path string) int64 {
	if path == "/v0/contributions/retrieval/search" {
		return maxRetrievalRequestBytes
	}
	return maxRequestBytes
}

var healthErrorCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Plugin serves one quivr-plugin.yaml.
type Plugin struct {
	m               *loadedManifest
	kinds           map[string]*kind
	routes          map[string]map[string]func(context.Context, *ReceiveRequest) (*Delivery, error)
	logger          *slog.Logger
	healthCheck     func(context.Context) error
	shutdownTimeout time.Duration
	configSch       *jsonschema.Schema
	spool           spool
	ingester        Ingester
	retriever       Retriever
	normalizer      Normalizer
	subscriber      Subscriber
	// configValid remembers digests of configurations configSch accepted, so
	// the identical configuration sent with every call is validated once.
	configMu    sync.Mutex
	configValid map[[32]byte]struct{}
	// subscriptionSchemas holds the subscription's declared expression and
	// configuration schemas, compiled on first use instead of per evaluation.
	subscriptionOnce    sync.Once
	subscriptionSchemas [2]declaredSchema
}

type kind struct {
	impl         Connector
	config       *jsonschema.Schema
	credential   *jsonschema.Schema
	routeSchemas map[string]*jsonschema.Schema
	// routeIndex is the immutable first-wins index of the declared API
	// routes, nil when the kind declares none.
	routeIndex routeIndex
	// optional: the manifest sets credential_required: false.
	optional bool
}

// Option configures a Plugin.
type Option func(*Plugin)

// WithLogger sets the base logger (default: text to stderr). Request loggers
// wrap it with credential redaction.
func WithLogger(l *slog.Logger) Option { return func(p *Plugin) { p.logger = l } }

// WithHealthCheck registers a readiness check invoked by GET /v0/health.
// Returning an error (or panicking) answers HTTP 503 with a retryable Plugin
// Protocol error envelope, matching the Python SDK's @plugin.health_check.
func WithHealthCheck(fn func(context.Context) error) Option {
	return func(p *Plugin) { p.healthCheck = fn }
}

// WithShutdownTimeout sets how long ServeAddr waits for in-flight requests to
// finish after its context is canceled (default 30s). Non-positive durations
// are ignored.
func WithShutdownTimeout(d time.Duration) Option {
	return func(p *Plugin) {
		if d > 0 {
			p.shutdownTimeout = d
		}
	}
}

// New loads the manifest at path. An empty path uses QUIVR_PLUGIN_MANIFEST,
// then quivr-plugin.yaml in the working directory.
func New(path string, opts ...Option) (*Plugin, error) {
	if path == "" {
		path = os.Getenv(EnvManifest)
	}
	if path == "" {
		path = "quivr-plugin.yaml"
	}
	m, err := loadManifest(path)
	if err != nil {
		return nil, err
	}
	p := &Plugin{
		m:               m,
		kinds:           map[string]*kind{},
		routes:          map[string]map[string]func(context.Context, *ReceiveRequest) (*Delivery, error){},
		logger:          slog.New(slog.NewTextHandler(os.Stderr, nil)),
		shutdownTimeout: DefaultShutdownTimeout,
	}
	for _, opt := range opts {
		opt(p)
	}
	if m.Configuration != nil && len(m.Configuration.Schema) > 0 {
		if p.configSch, err = compileDeclared(m.Configuration.Schema); err != nil {
			return nil, fmt.Errorf("configuration.schema: %w", err)
		}
	}
	if m.Connector == nil {
		return p, nil
	}
	for name, declared := range m.Connector.Kinds {
		k := &kind{optional: declared.CredentialRequired != nil && !*declared.CredentialRequired, routeSchemas: map[string]*jsonschema.Schema{}}
		if k.config, err = compileDeclared(declared.ConfigSchema); err != nil {
			return nil, fmt.Errorf("kind %s config_schema: %w", name, err)
		}
		if len(declared.CredentialSchema) > 0 {
			if k.credential, err = compileDeclared(declared.CredentialSchema); err != nil {
				return nil, fmt.Errorf("kind %s credential_schema: %w", name, err)
			}
		}
		if declared.API != nil {
			k.routeIndex = newRouteIndex(declared.API)
			for _, route := range declared.API.Routes {
				if len(route.RequestSchema) == 0 || string(route.RequestSchema) == "null" {
					continue
				}
				if k.routeSchemas[route.Name], err = compileDeclared(route.RequestSchema); err != nil {
					return nil, fmt.Errorf("kind %s route %s request_schema: %w", name, route.Name, err)
				}
			}
		}
		p.kinds[name] = k
	}
	return p, nil
}

// Manifest returns the loaded manifest.
func (p *Plugin) Manifest() Manifest { return p.m.Manifest }

// Connector registers the implementation of a declared kind.
func (p *Plugin) Connector(kindName string, impl Connector) error {
	k, ok := p.kinds[kindName]
	if !ok {
		return fmt.Errorf("kind %q is not declared under contributions.connector.kinds in the manifest", kindName)
	}
	k.impl = impl
	return nil
}

// MustConnector is Connector that panics on an undeclared kind.
func (p *Plugin) MustConnector(kindName string, impl Connector) *Plugin {
	if err := p.Connector(kindName, impl); err != nil {
		panic(err)
	}
	return p
}

// Route registers the handler for one declared secure Connector API route.
// The engine owns authentication; the SDK validates the declared route and
// request body before it invokes this handler.
func (p *Plugin) Route(kindName, routeName string, handler func(context.Context, *ReceiveRequest) (*Delivery, error)) error {
	if handler == nil {
		return fmt.Errorf("route %q for kind %q has a nil handler", routeName, kindName)
	}
	_, ok := p.kinds[kindName]
	if !ok {
		return fmt.Errorf("kind %q is not declared under contributions.connector.kinds in the manifest", kindName)
	}
	if p.m.Connector.Kinds[kindName].API == nil {
		return fmt.Errorf("kind %q does not declare Connector API routes", kindName)
	}
	declared := false
	for _, route := range p.m.Connector.Kinds[kindName].API.Routes {
		if route.Name == routeName {
			declared = true
			break
		}
	}
	if !declared {
		return fmt.Errorf("route %q for kind %q is not declared in the manifest", routeName, kindName)
	}
	byName := p.routes[kindName]
	if byName == nil {
		byName = map[string]func(context.Context, *ReceiveRequest) (*Delivery, error){}
		p.routes[kindName] = byName
	}
	if _, exists := byName[routeName]; exists {
		return fmt.Errorf("route %q for kind %q is already registered", routeName, kindName)
	}
	byName[routeName] = handler
	return nil
}

func (p *Plugin) checkRegistered() error {
	if p.m.Normalizer != nil && p.normalizer == nil {
		return fmt.Errorf("register the declared normalizer with Plugin.Normalizer")
	}
	if p.m.Subscription != nil && p.subscriber == nil {
		return fmt.Errorf("register the declared subscription with Plugin.Subscription")
	}
	if p.m.Ingestion != nil && p.ingester == nil {
		return fmt.Errorf("the manifest declares the ingestion Contribution; register an Ingester with Plugin.Ingestion")
	}
	if p.m.Retrieval != nil && p.retriever == nil {
		return fmt.Errorf("the manifest declares the retrieval Contribution; register a Retriever with Plugin.Retrieval")
	}
	if p.m.Connector == nil {
		return nil
	}
	var missing []string
	for name, k := range p.kinds {
		if k.impl == nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("no implementation registered for declared kinds %v", missing)
	}
	for name, k := range p.kinds {
		declared := p.m.Connector.Kinds[name]
		_, hasReceiver := k.impl.(Receiver)
		if !declared.Pushes() {
			continue
		}
		if declared.API == nil {
			if !hasReceiver {
				return fmt.Errorf("kind %q declares the push mode, so its implementation must implement Receiver", name)
			}
			continue
		}
		if hasReceiver {
			continue
		}
		var missing []string
		for _, route := range declared.API.Routes {
			if p.routes[name] == nil || p.routes[name][route.Name] == nil {
				missing = append(missing, route.Name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return fmt.Errorf("kind %q declares API routes, so register handlers for %v or implement Receiver", name, missing)
		}
	}
	if p.m.Connector.Attachments != nil {
		for name, k := range p.kinds {
			if _, ok := k.impl.(AttachmentSource); !ok {
				return fmt.Errorf("the manifest declares attachments, so kind %q must implement AttachmentSource", name)
			}
		}
	}
	return nil
}

// Handler serves the Plugin Protocol routes. It fails when a declared kind
// has no implementation.
func (p *Plugin) Handler() (http.Handler, error) {
	if err := p.checkRegistered(); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/health", p.serveHealth)
	mux.HandleFunc("GET /v0/discovery", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]any{
			"plugin_api":      p.m.pluginAPI,
			"plugin":          map[string]string{"id": p.m.ID, "version": p.m.Version},
			"manifest_digest": p.m.digest,
			"contributions":   p.contributions(),
		})
	})
	if p.m.Normalizer != nil {
		mux.HandleFunc("POST /v0/contributions/normalizer", p.serveNormalize)
	}
	if p.m.Subscription != nil {
		mux.HandleFunc("POST /v0/contributions/subscription", p.serveSubscription)
	}
	if p.m.Ingestion != nil {
		mux.HandleFunc("POST /v0/contributions/ingestion/segment_and_embed", p.serveSegmentAndEmbed)
		mux.HandleFunc("POST /v0/contributions/ingestion/embed_query", p.serveEmbedQuery)
	}
	if p.m.Retrieval != nil {
		mux.HandleFunc("POST /v0/contributions/retrieval/search", p.serveSearch)
	}
	if p.m.Connector == nil {
		return p.protocolHandler(mux), nil
	}
	mux.HandleFunc("POST /v0/contributions/connector/fetch", p.serveFetch)
	mux.HandleFunc("POST /v0/contributions/connector/check_credential", p.serveCheckCredential)
	if p.pushes() {
		mux.HandleFunc("POST /v0/contributions/connector/receive", p.serveReceive)
	}
	if p.m.Connector.Attachments != nil {
		mux.HandleFunc("POST /v0/contributions/connector/describe_attachment", p.serveDescribeAttachment)
		mux.HandleFunc("POST /v0/contributions/connector/upload_attachment", p.serveUploadAttachment)
		for _, kind := range p.kinds {
			if _, ok := kind.impl.(SmallAttachmentSource); ok {
				mux.HandleFunc("POST /v0/contributions/connector/read_small_attachment", p.serveReadSmallAttachment)
				break
			}
		}
	}
	return p.protocolHandler(mux), nil
}

func (p *Plugin) protocolHandler(mux http.Handler) http.Handler {
	h := mux
	if resolveAPIFeatures(p.m.pluginAPI).speaks("signed_calls") {
		h = p.authenticate(h)
	}
	return continueTrace(p.withManifestDigest(h))
}

func (p *Plugin) withManifestDigest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v0/") {
			w.Header().Set(ManifestDigestHeader, p.m.digest)
		}
		next.ServeHTTP(w, r)
	})
}

// healthRedactor collects values of declared manifest secrets and the plugin's
// signing key ring from the environment so health-check errors and panics never
// leak them into HTTP responses or logs.
func (p *Plugin) healthRedactor() Credential {
	seen := map[string]bool{}
	add := func(s string) {
		if s == "" {
			return
		}
		seen[s] = true
		if b, err := json.Marshal(s); err == nil {
			if escaped := strings.Trim(string(b), `"`); escaped != "" && escaped != s {
				seen[escaped] = true
			}
		}
	}
	if ring := os.Getenv(EnvSigningKeys); ring != "" {
		add(ring)
		for _, tok := range extractJSONStringValues(ring) {
			if tok.key == "secret" || len(tok.value) >= minSecretLength {
				add(tok.value)
			}
		}
	}
	// Declared manifest secrets have no minimum length, so redact every non-empty value.
	for _, s := range p.m.Secrets {
		add(os.Getenv(s.Name))
	}
	if len(seen) == 0 {
		return Credential{}
	}
	secrets := make([]string, 0, len(seen))
	for s := range seen {
		secrets = append(secrets, s)
	}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	return Credential{secrets: secrets}
}

type jsonStringValue struct {
	key   string
	value string
}

// extractJSONStringValues scans string literal values even in malformed JSON
// or objects with duplicate keys so omitted signing secrets are still redacted.
func extractJSONStringValues(raw string) []jsonStringValue {
	var out []jsonStringValue
	lastKey := ""
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		start := i
		i++
		closed := false
		for i < len(raw) {
			if raw[i] == '\\' {
				i += 2
				continue
			}
			if raw[i] == '"' {
				closed = true
				break
			}
			i++
		}
		var val string
		if closed {
			lit := raw[start : i+1]
			if json.Unmarshal([]byte(lit), &val) != nil {
				val = raw[start+1 : i]
			}
		} else {
			val = raw[start+1:]
		}
		j := i + 1
		for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\r' || raw[j] == '\n') {
			j++
		}
		if closed && j < len(raw) && raw[j] == ':' {
			lastKey = val
			continue
		}
		if val != "" {
			out = append(out, jsonStringValue{key: lastKey, value: val})
		}
		lastKey = ""
	}
	return out
}

func sanitizeHealthCode(code string, redact Credential) string {
	if !healthErrorCodePattern.MatchString(code) || redact.Redact(code) != code {
		return "unhealthy"
	}
	return code
}

func (p *Plugin) serveHealth(w http.ResponseWriter, r *http.Request) {
	if p.healthCheck == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	redact := p.healthRedactor()
	log := slog.New(redactingHandler{next: p.logger.Handler(), credential: redact})
	defer func() {
		if v := recover(); v != nil {
			log.Error("health check panicked", "panic", fmt.Sprint(v))
			writeJSON(w, http.StatusServiceUnavailable, envelope{
				Code:      "unhealthy",
				Message:   "the health check panicked; see the plugin log",
				Retryable: true,
			})
		}
	}()
	if err := p.healthCheck(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, p.healthErrorEnvelope(log, err, redact))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (p *Plugin) healthErrorEnvelope(log *slog.Logger, err error, redact Credential) envelope {
	var connErr *Error
	if errors.As(err, &connErr) {
		_, env := connErr.envelope()
		env.Code = sanitizeHealthCode(env.Code, redact)
		env.Message = truncate(redact.Redact(env.Message))
		env.Retryable = true
		if env.Class != ClassTransient {
			if env.RetryAfterSeconds > 0 {
				env.Class = ClassTransient
			} else {
				env.Class = ""
			}
		}
		return env
	}
	var ingestErr *IngestError
	if errors.As(err, &ingestErr) {
		code := sanitizeHealthCode(ingestErr.Code, redact)
		msg := redact.Redact(ingestErr.Message)
		if msg == "" {
			msg = code
		}
		return envelope{Code: code, Message: truncate(msg), Retryable: true}
	}
	var searchErr *SearchError
	if errors.As(err, &searchErr) {
		code := sanitizeHealthCode(searchErr.Code, redact)
		msg := redact.Redact(searchErr.Message)
		if msg == "" {
			msg = code
		}
		return envelope{Code: code, Message: truncate(msg), Retryable: true}
	}
	log.Error("health check failed", "error", err.Error())
	return envelope{
		Code:      "unhealthy",
		Message:   "the health check failed; see the plugin log",
		Retryable: true,
	}
}

// contributions lists the declared Contributions for discovery.
func (p *Plugin) contributions() []string {
	names := []string{}
	if p.m.Normalizer != nil {
		names = append(names, "normalizer")
	}
	if p.m.Subscription != nil {
		names = append(names, "subscription")
	}
	if p.m.Connector != nil {
		names = append(names, "connector")
	}
	if p.m.Ingestion != nil {
		names = append(names, "ingestion")
	}
	if p.m.Retrieval != nil {
		names = append(names, "retrieval")
	}
	return names
}

// listenAddr returns QUIVR_PLUGIN_HOST:QUIVR_PLUGIN_PORT (default 127.0.0.1:8080).
func listenAddr() string {
	host, port := os.Getenv(EnvHost), os.Getenv(EnvPort)
	if host == "" {
		host = "127.0.0.1"
	}
	if port == "" {
		port = "8080"
	}
	return net.JoinHostPort(host, port)
}

// Serve serves the inherited listener or binds QUIVR_PLUGIN_HOST:QUIVR_PLUGIN_PORT
// (default 127.0.0.1:8080) until SIGINT or SIGTERM.
func (p *Plugin) Serve() error {
	return p.ServeReady(nil)
}

// ServeReady is Serve with a callback that receives the bound address before
// the HTTP server starts.
func (p *Plugin) ServeReady(onReady func(addr string)) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return p.serve(ctx, listenFromEnv, onReady)
}

func listenFromEnv() (net.Listener, error) {
	value := os.Getenv(EnvListenFD)
	if value == "" {
		return net.Listen("tcp", listenAddr())
	}
	fd, err := strconv.Atoi(value)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("invalid %s: %q", EnvListenFD, value)
	}
	_ = os.Unsetenv(EnvListenFD)
	file := os.NewFile(uintptr(fd), "plugin listener")
	defer file.Close()
	return net.FileListener(file)
}

func (p *Plugin) newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       DefaultIdleTimeout,
	}
}

// ServeAddr listens on addr until ctx ends.
func (p *Plugin) ServeAddr(ctx context.Context, addr string) error {
	return p.serveAddr(ctx, addr, nil)
}

func (p *Plugin) serveAddr(ctx context.Context, addr string, onReady func(addr string)) error {
	if addr == "" {
		addr = ":http"
	}
	return p.serve(ctx, func() (net.Listener, error) {
		return net.Listen("tcp", addr)
	}, onReady)
}

func (p *Plugin) serve(ctx context.Context, listen func() (net.Listener, error), onReady func(addr string)) error {
	handler, err := p.Handler()
	if err != nil {
		return err
	}
	ln, err := listen()
	if err != nil {
		return err
	}
	if onReady != nil {
		onReady(ln.Addr().String())
	}
	return p.serveListener(ctx, ln, handler)
}

func (p *Plugin) serveListener(ctx context.Context, ln net.Listener, handler http.Handler) error {
	server := p.newHTTPServer(ln.Addr().String(), handler)
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(ln) }()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		timeout := p.shutdownTimeout
		if timeout <= 0 {
			timeout = DefaultShutdownTimeout
		}
		shutdown, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		err := server.Shutdown(shutdown)
		<-errs
		return err
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// refuse answers a terminal protocol refusal, scrubbing credential values.
func refuse(w http.ResponseWriter, status int, code, message string, credential Credential) {
	writeJSON(w, status, envelope{Code: code, Message: truncate(credential.Redact(message)), Retryable: false})
}

func truncate(s string) string {
	if len(s) > 1000 {
		return s[:1000] + "…"
	}
	if s == "" {
		return "error"
	}
	return s
}

// common is the part of both connector requests the SDK checks.
type common struct {
	Configuration json.RawMessage `json:"configuration"`
	Connector     Instance        `json:"connector"`
	Credential    json.RawMessage `json:"credential"`
}

// decode reads, schema-checks and semantically checks a request. It answers
// the refusal itself and returns nil when the request is invalid.
func (p *Plugin) decode(w http.ResponseWriter, r *http.Request, schema string, into any) (*kind, Credential) {
	body, err := requestBody(r)
	if err != nil || len(body) > maxRequestBytes {
		refuse(w, 400, "invalid_request", "the request body is unreadable or larger than 16 MiB", Credential{})
		return nil, Credential{}
	}
	var c common
	_ = json.Unmarshal(body, &c)
	credential := newCredential(c.Credential)
	if err := validate(schema, body); err != nil {
		refuse(w, 400, "invalid_request", err.Error(), credential)
		return nil, credential
	}
	k, ok := p.kinds[c.Connector.Kind]
	if !ok {
		refuse(w, 400, "unknown_kind", fmt.Sprintf("kind %q is not declared by %s", c.Connector.Kind, p.m.ID), credential)
		return nil, credential
	}
	if err := p.validateConfiguration(c.Configuration); err != nil {
		refuse(w, 400, "invalid_configuration", "configuration "+err.Error(), credential)
		return nil, credential
	}
	if err := validateWith(k.config, c.Connector.Config); err != nil {
		refuse(w, 400, "invalid_config", "connector config "+err.Error(), credential)
		return nil, credential
	}
	switch {
	case k.credential == nil && !credential.IsNull():
		refuse(w, 400, "invalid_credential", fmt.Sprintf("kind %q takes no credential", c.Connector.Kind), credential)
		return nil, credential
	case k.credential != nil && credential.IsNull() && !k.optional:
		refuse(w, 400, "invalid_credential", fmt.Sprintf("kind %q needs a credential", c.Connector.Kind), credential)
		return nil, credential
	case k.credential != nil && !credential.IsNull():
		// Only the location: a schema message may quote the value.
		if err := validateWith(k.credential, c.Credential); err != nil {
			refuse(w, 400, "invalid_credential", "the credential does not match the kind's credential_schema", credential)
			return nil, credential
		}
	}
	if err := json.Unmarshal(body, into); err != nil {
		refuse(w, 400, "invalid_request", err.Error(), credential)
		return nil, credential
	}
	return k, credential
}

// fail answers an error returned (or a panic raised) by an implementation.
func (p *Plugin) fail(w http.ResponseWriter, log *slog.Logger, err error, credential Credential) {
	var classified *Error
	if errors.As(err, &classified) {
		status, env := classified.envelope()
		env.Message = truncate(credential.Redact(env.Message))
		writeJSON(w, status, env)
		return
	}
	// An unclassified error is most often an I/O failure (a network error):
	// retry it. The message stays generic; the log keeps the detail.
	log.Error("connector failed with an unclassified error", "error", err.Error())
	writeJSON(w, 503, envelope{Code: "unexpected_error", Message: "the plugin failed with an unclassified error; see the plugin log", Retryable: true, Class: ClassTransient})
}

func (p *Plugin) recoverPanic(w http.ResponseWriter, log *slog.Logger) {
	if v := recover(); v != nil {
		log.Error("connector panicked", "panic", fmt.Sprint(v))
		writeJSON(w, 500, envelope{Code: "internal_error", Message: "the plugin failed unexpectedly; see the plugin log", Retryable: false, Class: ClassSource})
	}
}

func (p *Plugin) requestLogger(ctx context.Context, credential Credential, invocation string) *slog.Logger {
	sc := trace.SpanContextFromContext(ctx)
	id, _ := ctx.Value(requestIDKey{}).(string)
	traceID, spanID := "", ""
	if sc.IsValid() {
		traceID, spanID = sc.TraceID().String(), sc.SpanID().String()
	}
	return slog.New(redactingHandler{next: p.logger.Handler(), credential: credential}).With("invocation_id", invocation, "trace_id", traceID, "span_id", spanID, "request_id", id)
}

func (p *Plugin) serveFetch(w http.ResponseWriter, r *http.Request) {
	var req FetchRequest
	k, credential := p.decode(w, r, "plugins/v0/connector-fetch-request.schema.json", &req)
	if k == nil {
		return
	}
	req.logger = p.requestLogger(r.Context(), credential, req.InvocationID)
	defer p.recoverPanic(w, req.logger)
	ctx, cancel := context.WithTimeout(r.Context(), p.m.timeoutDur)
	defer cancel()
	page, err := k.impl.Fetch(ctx, &req)
	if errors.Is(err, ErrNotDue) {
		writeJSON(w, 200, pageJSON{Items: []Item{}, Checkpoint: req.Checkpoint, NotDue: true})
		return
	}
	if err != nil {
		p.fail(w, req.logger, err, credential)
		return
	}
	body, problem := p.encodePage(page)
	if problem != "" {
		req.logger.Error("the connector returned an invalid page", "problem", problem)
		writeJSON(w, 500, envelope{Code: "invalid_response", Message: truncate(credential.Redact(problem)), Retryable: false, Class: ClassSource})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(body)
}

// rawInputProblem judges attachment-only input: the source attachment first,
// then at most MaxCompanions companion attachments with their own keys.
func rawInputProblem(item Item) string {
	at := item.Attachments[0]
	shaped := len(item.Content.Relations) == 0 && at.Key == "source" && at.Role == "source" && len(item.Attachments) <= 1+MaxCompanions
	keys := map[string]bool{"source": true}
	for i, a := range item.Attachments {
		shaped = shaped && a.ParentKey == "" && len(a.Extensions) == 0
		if i > 0 {
			shaped = shaped && a.Role == CompanionRole && !keys[a.Key]
			keys[a.Key] = true
		}
	}
	if !shaped {
		return fmt.Sprintf("attachment-only input requires one attachment with key and role source first, then at most %d attachments with role companion and their own keys, no parent or Part extensions, and no relations", MaxCompanions)
	}
	return ""
}

// encodePage encodes a page and checks it the way the engine will: the
// response schema, max_items, the response size and the checkpoint and
// diagnostics bounds. It returns a problem description when the page is
// invalid.
func (p *Plugin) encodePage(page *Page) ([]byte, string) {
	if page == nil {
		return nil, "Fetch returned no page and no error"
	}
	seenRecords := map[string]struct{}{}
	for index, item := range page.Items {
		if _, seen := seenRecords[item.RecordKey]; seen && !page.AllowRepeatedRecordKeys {
			return nil, fmt.Sprintf("/items/%d/record_key: record key is duplicated", index)
		}
		seenRecords[item.RecordKey] = struct{}{}
		if problem := connectorItemProblem(item); problem != "" {
			return nil, fmt.Sprintf("/items/%d: %s", index, problem)
		}
		if item.Content != nil && item.Content.Kind == "manifest" && len(item.Content.Parts) == 0 {
			if len(item.Attachments) == 0 {
				return nil, "a connector Manifest needs at least one Part or attachment"
			}
			if problem := rawInputProblem(item); problem != "" {
				return nil, problem
			}
			if len(item.Attachments) > 1 && !resolveAPIFeatures(p.m.pluginAPI).speaks("companion_attachments") {
				return nil, "companion attachments require Plugin API " + FeatureSince["companion_attachments"]
			}
			if !resolveAPIFeatures(p.m.pluginAPI).speaks("connector_attachment_only") {
				return nil, "attachment-only Manifests require Plugin API " + FeatureSince["connector_attachment_only"]
			}
		}
	}
	checkpoint, err := json.Marshal(page.Checkpoint)
	if err != nil {
		return nil, "the checkpoint is not JSON-encodable: " + err.Error()
	}
	out := pageJSON{SubmissionConcurrency: page.SubmissionConcurrency, AllowRepeatedRecordKeys: page.AllowRepeatedRecordKeys, Items: page.Items, Checkpoint: checkpoint, More: page.More, Reads: page.Reads, Diagnostics: page.Diagnostics, Notice: page.Notice, Push: page.Push}
	if out.Items == nil {
		out.Items = []Item{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil, "the page is not JSON-encodable: " + err.Error()
	}
	body := buf.Bytes()
	diagnostics, _ := json.Marshal(page.Diagnostics)
	switch {
	case page.SubmissionConcurrency < 0 || page.SubmissionConcurrency > 32:
		return nil, fmt.Sprintf("submission_concurrency %d must be from 1 to 32; leave it zero for serial submission", page.SubmissionConcurrency)
	case page.SubmissionConcurrency != 0 && !resolveAPIFeatures(p.m.pluginAPI).speaks("connector_submission_concurrency"):
		return nil, "submission_concurrency requires Plugin API " + FeatureSince["connector_submission_concurrency"]
	case page.AllowRepeatedRecordKeys && !resolveAPIFeatures(p.m.pluginAPI).speaks("connector_ordered_records"):
		return nil, "allow_repeated_record_keys requires Plugin API " + FeatureSince["connector_ordered_records"]
	case p.m.Connector.Attachments == nil && hasAttachments(page.Items):
		return nil, "items carry attachments; declare contributions.connector.attachments in the manifest (Plugin API 0.4) and implement AttachmentSource"
	case len(page.Items) > p.m.maxItems:
		return nil, fmt.Sprintf("%d items exceed max_items %d; answer More and return the rest on the next page", len(page.Items), p.m.maxItems)
	case len(body) > p.m.maxBytes:
		return nil, fmt.Sprintf("the response is %d bytes; max_response_bytes is %d", len(body), p.m.maxBytes)
	case compactLen(checkpoint) > p.m.maxCheckpt:
		return nil, fmt.Sprintf("the checkpoint encodes to %d bytes; max_checkpoint_bytes is %d", compactLen(checkpoint), p.m.maxCheckpt)
	case p.pushProblem(page.Push) != "":
		return nil, p.pushProblem(page.Push)
	case page.Diagnostics != nil && len(diagnostics) > MaxDiagnosticsBytes:
		return nil, fmt.Sprintf("diagnostics encode to %d bytes; the core stores at most %d", len(diagnostics), MaxDiagnosticsBytes)
	}
	if err := validate("plugins/v0/connector-fetch-response.schema.json", body); err != nil {
		return nil, "the page does not match the response schema: " + err.Error()
	}
	return body, ""
}

// connectorItemProblem covers the item-level invariants that JSON Schema
// cannot express. In particular, allowing repeated Record Keys must not skip
// validation of a later revision in the same page.
func connectorItemProblem(item Item) string {
	hasContent := item.Content != nil
	if item.Withdraw && hasContent {
		return fmt.Sprintf("item %q has content and withdraw: true", item.RecordKey)
	}
	if item.Withdraw {
		if len(item.Attachments) > 0 || len(item.Extensions) > 0 {
			return fmt.Sprintf("item %q is withdrawn and carries attachments or extensions", item.RecordKey)
		}
		return ""
	}
	if !hasContent {
		return fmt.Sprintf("item %q has neither content nor withdraw: true", item.RecordKey)
	}
	if item.Content.Kind == "text" && strings.Contains(item.Content.Text, "\x00") {
		return fmt.Sprintf("item %q text contains NUL", item.RecordKey)
	}
	if len(item.Attachments) > 0 && item.Content.Kind != "manifest" {
		return fmt.Sprintf("item %q has attachments beside non-Manifest content", item.RecordKey)
	}
	return ""
}

func (p *Plugin) serveCheckCredential(w http.ResponseWriter, r *http.Request) {
	var req CredentialRequest
	k, credential := p.decode(w, r, "plugins/v0/connector-check-credential-request.schema.json", &req)
	if k == nil {
		return
	}
	req.logger = p.requestLogger(r.Context(), credential, req.InvocationID)
	defer p.recoverPanic(w, req.logger)
	ctx, cancel := context.WithTimeout(r.Context(), p.m.timeoutDur)
	defer cancel()
	status, err := k.impl.CheckCredential(ctx, &req)
	if err != nil {
		p.fail(w, req.logger, err, credential)
		return
	}
	out := credentialJSON{Status: "ok"}
	if status != nil && status.ExpiresAt != nil {
		t := status.ExpiresAt.UTC()
		out.ExpiresAt = &t
	}
	writeJSON(w, 200, out)
}

// maxCachedConfigurations bounds configValid; a plugin normally sees a handful.
const maxCachedConfigurations = 256

// validateConfiguration checks a request's configuration against the declared
// schema. Only accepted documents are cached, by SHA-256 of their exact bytes,
// so a refusal always reports its own first failing leaf.
func (p *Plugin) validateConfiguration(raw []byte) error {
	if p.configSch == nil {
		return nil
	}
	key := sha256.Sum256(raw)
	p.configMu.Lock()
	_, ok := p.configValid[key]
	p.configMu.Unlock()
	if ok {
		return nil
	}
	if err := validateWith(p.configSch, raw); err != nil {
		return err
	}
	p.configMu.Lock()
	if p.configValid == nil || len(p.configValid) >= maxCachedConfigurations {
		p.configValid = map[[32]byte]struct{}{}
	}
	p.configValid[key] = struct{}{}
	p.configMu.Unlock()
	return nil
}
