package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/logging"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

func (a *API) serveAccess(w http.ResponseWriter, r *http.Request) {
	if a.processWork != nil {
		r = r.WithContext(lifecycle.WithWorkContext(r.Context(), a.processWork))
	}
	surfaceBlocked := a.surfaceBlocked(r.URL.Path)
	var scope corpus.Scope
	keyID := ""
	if !surfaceBlocked {
		scope, keyID = a.auditKey(r)
	}
	r.Pattern = a.router.Pattern(r)
	if a.mcp != nil && r.URL.Path == mcpPath {
		r.Pattern = mcpPath
	}
	logRequest(w, r, keyID, a.pushClientIP(r).String(), a.loadMetrics, func(w *responseWriter, r *http.Request) {
		if a.draining != nil && a.draining() {
			writeError(w, publicerr.ContentUnavailable, nil)
			return
		}
		if surfaceBlocked {
			writeError(w, publicerr.NotFound, nil)
			return
		}
		a.serveAudited(w, r, scope, keyID)
	})
}

// WithDraining stops public request admissions during process shutdown.
func WithDraining(draining func() bool) Option { return func(a *API) { a.draining = draining } }

// WithLifecycle also binds durable request cleanup to the process grace budget.
func WithLifecycle(group *lifecycle.Group) Option {
	return func(a *API) {
		a.draining = group.Draining
		a.processWork = lifecycle.WorkContext(group.Context())
	}
}

const (
	headerRequestID     = "X-Request-Id"
	headerCorrelationID = "X-Correlation-Id"
	headerTraceID       = "X-Trace-Id"
	headerSpanID        = "X-Span-Id"
)

var httpServerSpanKind = trace.WithSpanKind(trace.SpanKindServer)

// AccessLog adds the same event envelope to private probe HTTP requests.
// The handler must use registered route patterns rather than raw request paths.
func AccessLog(next http.Handler, metrics ...*telemetry.LoadMetrics) http.Handler {
	var load *telemetry.LoadMetrics
	if len(metrics) > 0 {
		load = metrics[0]
	}
	mux, _ := next.(*http.ServeMux)
	var probeMethods []string
	if mux != nil {
		probeMethods = telemetry.HTTPMethods()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mux != nil {
			_, pattern := mux.Handler(r)
			if pattern == "" {
				// A method rejection still belongs to its registered path. Ask
				// the mux using fixed methods without dispatching a handler or
				// copying the request struct. ServeMux.Handler only reads
				// r.Method, r.Host and r.URL synchronously without mutating r.
				origMethod := r.Method
				for _, method := range probeMethods {
					if method == origMethod {
						continue
					}
					r.Method = method
					_, pattern = mux.Handler(r)
					if pattern != "" {
						break
					}
				}
				r.Method = origMethod
			}
			if _, path, found := strings.Cut(pattern, " "); found {
				pattern = path
			}
			r.Pattern = pattern
		}
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		logRequest(w, r, "", ip, load, func(w *responseWriter, r *http.Request) { next.ServeHTTP(w, r) })
	})
}

func logRequest(w http.ResponseWriter, r *http.Request, keyID, ip string, metrics *telemetry.LoadMetrics, next func(*responseWriter, *http.Request)) {
	start := time.Now()
	correlationID := callerID(r.Header, headerCorrelationID)
	id := callerID(r.Header, headerRequestID)
	if id == "" {
		id = correlationID
	}
	if id == "" {
		var requestID [16]byte
		_, _ = rand.Read(requestID[:])
		id = hex.EncodeToString(requestID[:])
	}
	if correlationID == "" {
		correlationID = id
	}
	header := w.Header()
	header.Set(headerRequestID, id)
	header.Set(headerCorrelationID, correlationID)
	ctx := telemetry.Extract(logging.WithRequestID(r.Context(), id), r.Header)
	route := r.Pattern
	if route == "" {
		route = "unmatched"
	}
	method := telemetry.HTTPMethod(r.Method)
	spanName := method + " " + route
	var finish func(int, time.Duration)
	if metrics != nil {
		finish = metrics.Begin(route, method)
	}
	observed := &responseWriter{ResponseWriter: w}
	ctx, span := telemetry.Start(ctx, spanName, httpServerSpanKind, trace.WithAttributes(attribute.String("http.route", route), attribute.String("http.request.method", method), attribute.String("correlation_id", correlationID)))
	sc := span.SpanContext()
	if sc.IsValid() {
		header.Set(headerTraceID, sc.TraceID().String())
		header.Set(headerSpanID, sc.SpanID().String())
	}
	r = r.WithContext(ctx)
	finished := false
	defer func() {
		elapsed := time.Since(start)
		status := observed.status
		metricStatus := status
		if status == 0 {
			status = http.StatusOK
			if finished {
				metricStatus = http.StatusOK
			} else {
				metricStatus = http.StatusInternalServerError
			}
		}
		if span.IsRecording() {
			span.SetName(spanName)
			span.SetAttributes(attribute.String("http.route", route), attribute.Int("http.response.status_code", status))
			if status >= 500 {
				span.SetStatus(codes.Error, "request failed")
			}
		}
		if logger := slog.Default(); logger.Enabled(ctx, slog.LevelInfo) {
			logger.LogAttrs(ctx, slog.LevelInfo, "http request",
				slog.String("request_id", id),
				slog.String("correlation_id", correlationID),
				slog.String("route", route),
				slog.String("method", method),
				slog.Int("status", status),
				slog.Float64("duration_ms", float64(elapsed.Microseconds())/1000),
				slog.Int("response_size", observed.size),
				slog.String("client_ip", ip),
				slog.String("api_key_id", keyID),
				slog.String("error_code", observed.errorCode),
			)
		}
		span.End()
		if finish != nil {
			finish(metricStatus, elapsed)
		}
	}()
	next(observed, r)
	finished = true
}

type responseWriter struct {
	http.ResponseWriter
	status, size int
	errorCode    string
	beforeFinal  func(int, string) error
	writeErr     error
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *responseWriter) SetErrorCode(code string)    { w.errorCode = code }
func (w *responseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if status >= 200 {
		if before := w.beforeFinal; before != nil {
			w.beforeFinal = nil
			if err := before(status, w.errorCode); err != nil {
				w.Header().Del("Content-Disposition")
				w.Header().Del("Content-Length")
				w.Header().Del("Location")
				writeError(w, publicerr.StorageUnavailable, nil)
				w.writeErr = err
				return
			}
		}
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *responseWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	n, err := w.ResponseWriter.Write(data)
	w.size += n
	return n, err
}
func (w *responseWriter) FlushError() error {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.writeErr != nil {
		return w.writeErr
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// callerID returns the single, valid value a caller sent in header, or "".
func callerID(h http.Header, header string) string {
	if values := h.Values(header); len(values) == 1 && validRequestID(values[0]) {
		return values[0]
	}
	return ""
}

// Caller request IDs are bounded opaque correlation values, never free text.
func validRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}
