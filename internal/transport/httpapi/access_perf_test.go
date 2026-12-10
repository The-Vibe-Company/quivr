package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/logging"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// legacyLogRequest preserves the pre-optimization implementation for paired
// parity tests and before/after benchmarks.
func legacyLogRequest(w http.ResponseWriter, r *http.Request, keyID, ip string, metrics *telemetry.LoadMetrics, next func(*responseWriter, *http.Request)) {
	start := time.Now()
	var requestID [16]byte
	_, _ = rand.Read(requestID[:])
	correlationID := legacyCallerID(r.Header, "X-Correlation-ID")
	id := legacyCallerID(r.Header, "X-Request-ID")
	if id == "" {
		id = correlationID
	}
	if id == "" {
		id = hex.EncodeToString(requestID[:])
	}
	if correlationID == "" {
		correlationID = id
	}
	w.Header().Set("X-Request-ID", id)
	w.Header().Set("X-Correlation-ID", correlationID)
	ctx := telemetry.Extract(logging.WithRequestID(r.Context(), id), r.Header)
	route := r.Pattern
	if route == "" {
		route = "unmatched"
	}
	finish := metrics.Begin(route, telemetry.HTTPMethod(r.Method))
	observed := &responseWriter{ResponseWriter: w}
	metricStatus := http.StatusInternalServerError
	defer func() {
		if observed.status != 0 {
			metricStatus = observed.status
		}
		finish(metricStatus, time.Since(start))
	}()
	ctx, span := telemetry.Start(ctx, telemetry.HTTPMethod(r.Method)+" "+route, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attribute.String("http.route", route), attribute.String("http.request.method", telemetry.HTTPMethod(r.Method)), attribute.String("correlation_id", correlationID)))
	defer span.End()
	sc := span.SpanContext()
	if sc.IsValid() {
		w.Header().Set("X-Trace-ID", sc.TraceID().String())
		w.Header().Set("X-Span-ID", sc.SpanID().String())
	}
	r = r.WithContext(ctx)
	defer func() {
		method := telemetry.HTTPMethod(r.Method)
		status := observed.status
		if status == 0 {
			status = http.StatusOK
		}
		span.SetName(method + " " + route)
		span.SetAttributes(attribute.String("http.route", route), attribute.Int("http.response.status_code", status))
		if status >= 500 {
			span.SetStatus(codes.Error, "request failed")
		}
		slog.InfoContext(r.Context(), "http request", "request_id", id, "correlation_id", correlationID, "route", route, "method", method,
			"status", status, "duration_ms", float64(time.Since(start).Microseconds())/1000,
			"response_size", observed.size, "client_ip", ip, "api_key_id", keyID, "error_code", observed.errorCode)
	}()
	next(observed, r)
	metricStatus = http.StatusOK
}

func legacyCallerID(h http.Header, header string) string {
	if values := h.Values(header); len(values) == 1 && validRequestID(values[0]) {
		return values[0]
	}
	return ""
}

func legacyAccessLog(next http.Handler, metrics ...*telemetry.LoadMetrics) http.Handler {
	var load *telemetry.LoadMetrics
	if len(metrics) > 0 {
		load = metrics[0]
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mux, ok := next.(*http.ServeMux); ok {
			_, pattern := mux.Handler(r)
			if pattern == "" {
				probe := *r
				for _, method := range telemetry.HTTPMethods() {
					probe.Method = method
					_, pattern = mux.Handler(&probe)
					if pattern != "" {
						break
					}
				}
			}
			if _, path, found := strings.Cut(pattern, " "); found {
				pattern = path
			}
			r.Pattern = pattern
		}
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		legacyLogRequest(w, r, "", ip, load, func(w *responseWriter, r *http.Request) { next.ServeHTTP(w, r) })
	})
}

func isLowerHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func TestValidRequestIDBoundaries(t *testing.T) {
	maxValid := strings.Repeat("a", 128)
	tooLong := strings.Repeat("a", 129)
	for _, tc := range []struct {
		name string
		id   string
		want bool
	}{
		{"empty", "", false},
		{"single", "a", true},
		{"all allowed classes", "azAZ09-_.", true},
		{"max length 128", maxValid, true},
		{"over max length 129", tooLong, false},
		{"space rejected", "req 1", false},
		{"slash rejected", "req/1", false},
		{"newline rejected", "req\n1", false},
		{"utf8 multibyte rejected", "req-é", false},
		{"invalid utf8 rejected", "req-\xff", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validRequestID(tc.id); got != tc.want {
				t.Fatalf("validRequestID(%q) = %t, want %t", tc.id, got, tc.want)
			}
		})
	}
}

func TestLogRequestIDPrecedenceAndRandomFallback(t *testing.T) {
	var logs bytes.Buffer
	logger, err := logging.New(&logs, logging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	previous := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(previous) })

	for _, tc := range []struct {
		name      string
		reqIDs    []string
		corrIDs   []string
		wantReqID string
		wantCorr  string
	}{
		{"request and correlation both valid", []string{"req-123"}, []string{"corr-456"}, "req-123", "corr-456"},
		{"request only propagates to correlation", []string{"req-only.1"}, nil, "req-only.1", "req-only.1"},
		{"correlation only propagates to request", nil, []string{"corr_only-2"}, "corr_only-2", "corr_only-2"},
		{"invalid request falls back to valid correlation", []string{"bad id!"}, []string{"corr-valid"}, "corr-valid", "corr-valid"},
		{"repeated request falls back to valid correlation", []string{"r1", "r2"}, []string{"corr-valid"}, "corr-valid", "corr-valid"},
		{"valid request with invalid correlation uses request for both", []string{"req-valid"}, []string{"bad corr!"}, "req-valid", "req-valid"},
		{"valid request with repeated correlation uses request for both", []string{"req-valid"}, []string{"c1", "c2"}, "req-valid", "req-valid"},
		{"neither header generates 16-byte lowercase hex", nil, nil, "", ""},
		{"both invalid generates 16-byte lowercase hex", []string{"bad req"}, []string{"bad corr"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			req := httptest.NewRequest(http.MethodGet, "/v0/search", nil)
			req.Pattern = "/v0/search"
			if tc.reqIDs != nil {
				req.Header[headerRequestID] = tc.reqIDs
			}
			if tc.corrIDs != nil {
				req.Header[headerCorrelationID] = tc.corrIDs
			}
			rec := httptest.NewRecorder()
			var ctxReqID string
			logRequest(rec, req, "key_1", "192.0.2.1", nil, func(w *responseWriter, r *http.Request) {
				ctxReqID = logging.RequestID(r.Context())
				w.WriteHeader(http.StatusOK)
			})
			gotReq := rec.Header().Get("X-Request-ID")
			gotCorr := rec.Header().Get("X-Correlation-ID")
			if tc.wantReqID == "" {
				if !isLowerHex32(gotReq) || gotCorr != gotReq {
					t.Fatalf("random fallback: X-Request-ID=%q X-Correlation-ID=%q, want 32-char lowercase hex equal", gotReq, gotCorr)
				}
			} else if gotReq != tc.wantReqID || gotCorr != tc.wantCorr {
				t.Fatalf("headers: got req=%q corr=%q, want req=%q corr=%q", gotReq, gotCorr, tc.wantReqID, tc.wantCorr)
			}
			if ctxReqID != gotReq {
				t.Fatalf("context request_id=%q, want %q", ctxReqID, gotReq)
			}
			var event map[string]any
			if err := json.NewDecoder(&logs).Decode(&event); err != nil {
				t.Fatal(err)
			}
			if event["request_id"] != gotReq || event["correlation_id"] != gotCorr {
				t.Fatalf("log event=%v, want request_id=%q correlation_id=%q", event, gotReq, gotCorr)
			}
		})
	}

	// Consecutive random fallbacks must produce distinct 16-byte hex IDs.
	r1, r2 := httptest.NewRecorder(), httptest.NewRecorder()
	logRequest(r1, httptest.NewRequest(http.MethodGet, "/x", nil), "", "127.0.0.1", nil, func(w *responseWriter, _ *http.Request) { w.WriteHeader(200) })
	logRequest(r2, httptest.NewRequest(http.MethodGet, "/x", nil), "", "127.0.0.1", nil, func(w *responseWriter, _ *http.Request) { w.WriteHeader(200) })
	id1, id2 := r1.Header().Get("X-Request-ID"), r2.Header().Get("X-Request-ID")
	if !isLowerHex32(id1) || !isLowerHex32(id2) || id1 == id2 {
		t.Fatalf("expected distinct 32-char lowercase hex IDs, got %q and %q", id1, id2)
	}
}

func TestLogRequestMatchesLegacySpanAndStructuredLogs(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	oldProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(oldProvider)
		_ = provider.Shutdown(context.Background())
	})

	var logs bytes.Buffer
	logger, err := logging.New(&logs, logging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	oldLogger := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	for _, tc := range []struct {
		name      string
		method    string
		pattern   string
		reqID     string
		corrID    string
		status    int
		body      string
		errorCode string
		keyID     string
	}{
		{"ok matched", http.MethodPost, "/v0/search", "req-1", "corr-1", http.StatusOK, `{"ok":true}`, "", "key-a"},
		{"implicit 200", http.MethodGet, "/v0/records", "req-2", "", 0, "", "", "key-b"},
		{"server error sets span error", http.MethodDelete, "/v0/corpora/{corpus_id}", "", "corr-3", http.StatusServiceUnavailable, `{"code":"unavailable"}`, "storage_unavailable", ""},
		{"custom method unmatched", "BREW", "", "req-4", "corr-4", http.StatusNotFound, `{"code":"not_found"}`, "not_found", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(fn func(http.ResponseWriter, *http.Request, string, string, *telemetry.LoadMetrics, func(*responseWriter, *http.Request))) (http.Header, map[string]any, tracetest.SpanStub) {
				exporter.Reset()
				logs.Reset()
				req := httptest.NewRequest(tc.method, "/raw-path?secret=1", nil)
				req.Pattern = tc.pattern
				if tc.reqID != "" {
					req.Header.Set("X-Request-ID", tc.reqID)
				}
				if tc.corrID != "" {
					req.Header.Set("X-Correlation-ID", tc.corrID)
				}
				req.Header.Set("traceparent", "00-11111111111111111111111111111111-2222222222222222-01")
				rec := httptest.NewRecorder()
				fn(rec, req, tc.keyID, "198.51.100.4", nil, func(w *responseWriter, _ *http.Request) {
					if tc.errorCode != "" {
						w.SetErrorCode(tc.errorCode)
					}
					if tc.status != 0 {
						w.WriteHeader(tc.status)
					}
					if tc.body != "" {
						_, _ = w.Write([]byte(tc.body))
					}
				})
				var event map[string]any
				if err := json.NewDecoder(&logs).Decode(&event); err != nil {
					t.Fatal(err)
				}
				spans := exporter.GetSpans()
				if len(spans) != 1 {
					t.Fatalf("got %d spans, want 1", len(spans))
				}
				return rec.Header(), event, spans[0]
			}

			wantHdr, wantEvent, wantSpan := run(legacyLogRequest)
			gotHdr, gotEvent, gotSpan := run(logRequest)

			for _, h := range []string{"X-Request-ID", "X-Correlation-ID", "X-Trace-ID"} {
				if gotHdr.Get(h) != wantHdr.Get(h) {
					t.Fatalf("header %s: got %q want %q", h, gotHdr.Get(h), wantHdr.Get(h))
				}
			}
			if gotHdr.Get("X-Span-ID") == "" {
				t.Fatal("missing X-Span-ID header")
			}

			if gotSpan.Name != wantSpan.Name || gotSpan.SpanKind != wantSpan.SpanKind || gotSpan.Status != wantSpan.Status {
				t.Fatalf("span mismatch: got (%q, %v, %+v) want (%q, %v, %+v)",
					gotSpan.Name, gotSpan.SpanKind, gotSpan.Status,
					wantSpan.Name, wantSpan.SpanKind, wantSpan.Status)
			}
			gotAttrs := spanAttrMap(gotSpan.Attributes)
			wantAttrs := spanAttrMap(wantSpan.Attributes)
			if len(gotAttrs) != len(wantAttrs) {
				t.Fatalf("span attrs len: got %v want %v", gotAttrs, wantAttrs)
			}
			for k, v := range wantAttrs {
				if gotAttrs[k] != v {
					t.Fatalf("span attr %s: got %q want %q", k, gotAttrs[k], v)
				}
			}

			for _, field := range []string{"msg", "level", "request_id", "correlation_id", "route", "method", "status", "response_size", "client_ip", "api_key_id", "error_code", "trace_id"} {
				if gotEvent[field] != wantEvent[field] {
					t.Fatalf("log field %s: got %#v want %#v", field, gotEvent[field], wantEvent[field])
				}
			}
			if gotEvent["duration_ms"] == nil || gotEvent["span_id"] != gotHdr.Get("X-Span-ID") {
				t.Fatalf("log event missing duration_ms or span_id: %+v", gotEvent)
			}
		})
	}
}

func spanAttrMap(attrs []attribute.KeyValue) map[string]string {
	out := make(map[string]string, len(attrs))
	for _, kv := range attrs {
		out[string(kv.Key)] = kv.Value.Emit()
	}
	return out
}

func TestAccessLogMethodRejectionAndUnmatchedPreserveMethod(t *testing.T) {
	var logs bytes.Buffer
	logger, err := logging.New(&logs, logging.Options{})
	if err != nil {
		t.Fatal(err)
	}
	oldLogger := slog.Default()
	slog.SetDefault(logger)
	t.Cleanup(func() { slog.SetDefault(oldLogger) })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("handler saw method %q, want GET", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /probe/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	m := telemetry.NewLoadMetrics()
	m.RegisterRoutes("/readyz", "/probe/{id}")
	handler := AccessLog(mux, m)

	for _, tc := range []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantRoute  string
		wantMethod string
	}{
		{"matched GET", http.MethodGet, "/readyz", http.StatusOK, "/readyz", "GET"},
		{"method rejected POST on GET route", http.MethodPost, "/readyz", http.StatusMethodNotAllowed, "/readyz", "POST"},
		{"method rejected GET on POST route", http.MethodGet, "/probe/123", http.StatusMethodNotAllowed, "/probe/{id}", "GET"},
		{"unmatched GET", http.MethodGet, "/does-not-exist", http.StatusNotFound, "unmatched", "GET"},
		{"custom method on registered route", "PURGE", "/readyz", http.StatusMethodNotAllowed, "/readyz", "OTHER"},
		{"custom method on unmatched route", "PURGE", "/does-not-exist", http.StatusNotFound, "unmatched", "OTHER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("X-Request-ID", "probe-req-1")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if req.Method != tc.method {
				t.Fatalf("req.Method mutated: got %q want %q", req.Method, tc.method)
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("status: got %d want %d", rec.Code, tc.wantStatus)
			}
			var event map[string]any
			if err := json.NewDecoder(&logs).Decode(&event); err != nil {
				t.Fatal(err)
			}
			if event["route"] != tc.wantRoute || event["method"] != tc.wantMethod || event["request_id"] != "probe-req-1" {
				t.Fatalf("event=%+v, want route=%q method=%q request_id=probe-req-1", event, tc.wantRoute, tc.wantMethod)
			}
		})
	}
}

type accessBenchResponseWriter struct {
	header http.Header
}

func (w *accessBenchResponseWriter) Header() http.Header         { return w.header }
func (w *accessBenchResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *accessBenchResponseWriter) WriteHeader(int)             {}

func BenchmarkLogRequest(b *testing.B) {
	noopNext := func(w *responseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}

	type scenario struct {
		name    string
		reqID   string
		corrID  string
		jsonLog bool
	}
	scenarios := []scenario{
		{name: "caller_request_id", reqID: "bff-req-0192837465"},
		{name: "caller_correlation_id", corrID: "bff-corr-0192837465"},
		{name: "no_caller_ids"},
		{name: "caller_request_id_json_log", reqID: "bff-req-0192837465", jsonLog: true},
	}

	for _, sc := range scenarios {
		b.Run(sc.name, func(b *testing.B) {
			previous := slog.Default()
			if sc.jsonLog {
				logger, err := logging.New(io.Discard, logging.Options{})
				if err != nil {
					b.Fatal(err)
				}
				slog.SetDefault(logger)
			} else {
				slog.SetDefault(slog.New(slog.DiscardHandler))
			}
			b.Cleanup(func() { slog.SetDefault(previous) })

			runBench := func(b *testing.B, fn func(http.ResponseWriter, *http.Request, string, string, *telemetry.LoadMetrics, func(*responseWriter, *http.Request))) {
				m := telemetry.NewLoadMetrics()
				m.RegisterRoutes("/v0/search")
				req := httptest.NewRequest(http.MethodPost, "/v0/search", nil)
				req.Pattern = "/v0/search"
				if sc.reqID != "" {
					req.Header.Set("X-Request-ID", sc.reqID)
				}
				if sc.corrID != "" {
					req.Header.Set("X-Correlation-ID", sc.corrID)
				}
				w := &accessBenchResponseWriter{header: make(http.Header, 4)}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					clear(w.header)
					fn(w, req, "key_bench", "192.0.2.10", m, noopNext)
				}
			}

			b.Run("legacy", func(b *testing.B) { runBench(b, legacyLogRequest) })
			b.Run("optimized", func(b *testing.B) { runBench(b, logRequest) })
		})
	}
}

func BenchmarkAccessLogRoutes(b *testing.B) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	b.Cleanup(func() { slog.SetDefault(previous) })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	for _, tc := range []struct {
		name   string
		method string
		path   string
	}{
		{"unmatched", http.MethodGet, "/unknown/probe/path"},
		{"method_rejected", http.MethodPost, "/readyz"},
		{"matched", http.MethodGet, "/readyz"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			runBench := func(b *testing.B, wrap func(http.Handler, ...*telemetry.LoadMetrics) http.Handler) {
				m := telemetry.NewLoadMetrics()
				m.RegisterRoutes("/healthz", "/readyz", "/metrics")
				h := wrap(mux, m)
				req := httptest.NewRequest(tc.method, tc.path, nil)
				req.Header.Set("X-Request-ID", "probe-req-123456")
				w := &accessBenchResponseWriter{header: make(http.Header, 4)}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					clear(w.header)
					h.ServeHTTP(w, req)
				}
			}
			b.Run("legacy", func(b *testing.B) { runBench(b, legacyAccessLog) })
			b.Run("optimized", func(b *testing.B) { runBench(b, AccessLog) })
		})
	}
}
