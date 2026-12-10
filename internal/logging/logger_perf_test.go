package logging

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// Legacy reference implementations kept here for exhaustive parity tests and
// paired legacy-vs-optimized benchmarks.

func legacySanitizeString(secrets []string, value string) string {
	for _, secret := range secrets {
		value = strings.ReplaceAll(value, secret, redactedValue)
	}
	value = urlPattern.ReplaceAllStringFunc(value, sanitizeURL)
	value = secretAssignmentPattern.ReplaceAllString(value, `${1}`+redactedValue)
	return authorizationPattern.ReplaceAllString(value, `${1}`+redactedValue)
}

func legacySensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	lower = strings.ReplaceAll(lower, "-", "_")
	switch lower {
	case "api_key_id", "credential_deposits":
		return false
	}
	lower = strings.ReplaceAll(lower, "_", "")
	for _, term := range []string{"authorization", "password", "token", "secret", "credential", "configuration", "apikey", "privatekey", "cookie"} {
		if strings.Contains(lower, term) {
			return true
		}
	}
	return false
}

func legacyErrorKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "error", "errors", "err", "cause", "causes", "exception", "exceptions":
		return true
	}
	return strings.HasSuffix(lower, "_error") || strings.HasSuffix(lower, ".error")
}

type legacySafeHandler struct {
	next        slog.Handler
	secrets     []string
	redactGroup bool
	attrs       []slog.Attr
	groups      []string
}

func newLegacyLogger(writer io.Writer, options Options) (*slog.Logger, error) {
	if writer == nil {
		return nil, errors.New("log writer is nil")
	}
	level, err := parseLevel(options.Level)
	if err != nil {
		return nil, err
	}
	secrets := normalizeSecrets(options.Secrets)
	service := options.Service
	if service == "" {
		service = "quivr"
	}
	version := options.Version
	if version == "" {
		version = defaultValue
	}
	instance := options.Instance
	if instance == "" {
		instance = processInstance()
	}
	environment := options.Environment
	if environment == "" {
		environment = defaultValue
	}
	jsonHandler := slog.NewJSONHandler(writer, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == "time" {
				attr.Key = "ts"
				attr.Value = slog.TimeValue(attr.Value.Time().UTC())
			}
			return attr
		},
	})
	base := []slog.Attr{
		slog.String("service", legacySanitizeString(secrets, service)),
		slog.String("version", legacySanitizeString(secrets, version)),
		slog.String("instance", legacySanitizeString(secrets, instance)),
		slog.String("environment", legacySanitizeString(secrets, environment)),
	}
	return slog.New(&legacySafeHandler{
		next:    jsonHandler.WithAttrs(base),
		secrets: secrets,
	}), nil
}

func (h *legacySafeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *legacySafeHandler) Handle(ctx context.Context, record slog.Record) error {
	clean := slog.NewRecord(record.Time, record.Level, legacySanitizeString(h.secrets, record.Message), record.PC)
	id := RequestID(ctx)
	sc := trace.SpanContextFromContext(ctx)
	for _, attr := range h.attrs {
		clean.AddAttrs(legacyWithoutRequestID(attr, id != ""))
	}
	var attrs []slog.Attr
	record.Attrs(func(attr slog.Attr) bool {
		attrs = append(attrs, legacyWithoutRequestID(h.sanitizeAttr(attr, h.redactGroup), id != ""))
		return true
	})
	clean.AddAttrs(wrapGroups(h.groups, attrs)...)
	if id != "" {
		clean.AddAttrs(slog.String("request_id", legacySanitizeString(h.secrets, id)))
	}
	clean.AddAttrs(slog.String("trace_id", traceID(sc)), slog.String("span_id", spanID(sc)))
	return h.next.Handle(ctx, clean)
}

func legacyWithoutRequestID(attr slog.Attr, remove bool) slog.Attr {
	if !remove && attr.Key != "trace_id" && attr.Key != "span_id" {
		return attr
	}
	if attr.Key == "trace_id" || attr.Key == "span_id" {
		return slog.Attr{}
	}
	if attr.Key == "request_id" {
		return slog.Attr{}
	}
	if attr.Value.Kind() == slog.KindGroup {
		var children []slog.Attr
		for _, child := range attr.Value.Group() {
			children = append(children, legacyWithoutRequestID(child, true))
		}
		attr.Value = slog.GroupValue(children...)
	}
	return attr
}

func (h *legacySafeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	copy := *h
	var clean []slog.Attr
	for _, attr := range attrs {
		clean = append(clean, h.sanitizeAttr(attr, h.redactGroup))
	}
	copy.attrs = append(append([]slog.Attr(nil), h.attrs...), wrapGroups(h.groups, clean)...)
	return &copy
}

func (h *legacySafeHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	copy := *h
	copy.groups = append(append([]string(nil), h.groups...), fieldName(legacySanitizeString(h.secrets, name)))
	copy.redactGroup = h.redactGroup || legacySensitiveKey(name)
	return &copy
}

func (h *legacySafeHandler) sanitizeAttr(attr slog.Attr, redactAll bool) slog.Attr {
	if attr.Equal(slog.Attr{}) {
		return attr
	}
	if redactAll || legacySensitiveKey(attr.Key) || legacyErrorKey(attr.Key) {
		return slog.String(attr.Key, redactedValue)
	}
	return slog.Attr{Key: fieldName(attr.Key), Value: h.sanitizeValue(attr.Value)}
}

func (h *legacySafeHandler) sanitizeGroupAttr(attr slog.Attr, redactAll bool) slog.Attr {
	if attr.Equal(slog.Attr{}) {
		return attr
	}
	if redactAll || legacySensitiveKey(attr.Key) || legacyErrorKey(attr.Key) || valueIsError(attr.Value) {
		return slog.String(attr.Key, redactedValue)
	}
	return slog.Attr{Key: fieldName(attr.Key), Value: h.sanitizeValue(attr.Value)}
}

func (h *legacySafeHandler) sanitizeValue(value slog.Value) slog.Value {
	switch value.Kind() {
	case slog.KindString:
		return slog.StringValue(legacySanitizeString(h.secrets, value.String()))
	case slog.KindBool, slog.KindInt64, slog.KindUint64, slog.KindFloat64,
		slog.KindDuration, slog.KindTime:
		return value
	case slog.KindGroup:
		attrs := value.Group()
		clean := make([]slog.Attr, 0, len(attrs))
		for _, attr := range attrs {
			clean = append(clean, h.sanitizeGroupAttr(attr, false))
		}
		return slog.GroupValue(clean...)
	case slog.KindLogValuer:
		return slog.StringValue(redactedValue)
	case slog.KindAny:
		if diagnostic, ok := value.Any().(Diagnostic); ok {
			return slog.StringValue(string(diagnostic))
		}
		if value.Any() == nil {
			return slog.AnyValue(nil)
		}
		return slog.StringValue(redactedValue)
	default:
		return slog.StringValue(redactedValue)
	}
}

type secretLogValuer struct {
	secret string
}

func (v secretLogValuer) LogValue() slog.Value {
	return slog.StringValue(v.secret)
}

func TestSanitizeStringSecurityParity(t *testing.T) {
	secretSets := [][]string{
		nil,
		{"", ""},
		{"x"},
		{"sentinel-secret-123"},
		{"sentinel-secret-123", "sentinel-secret-123", "", "super-long-sentinel-secret-123-extended", "db-pass-999", "webhook-signing-key-42"},
	}

	inputs := []string{
		"",
		"ok",
		"GET",
		"/v0/search",
		"request completed without punctuation",
		"2026-10-06T12:00:00.123Z",
		"host:8080",
		"a=b",
		"id=12345",
		"err: timeout",
		`{"status":200,"method":"GET","path":"/v0/search","latency_ms":12}`,
		"2026-10-06T12:00:00Z failed connecting to auth token service",
		"id=123 password",
		"x",
		"contains x inside",
		"contains sentinel-secret-123 twice sentinel-secret-123",
		"longest wins super-long-sentinel-secret-123-extended and db-pass-999 and webhook-signing-key-42",
		// URLs
		"://missing-scheme",
		"a://b",
		"http://",
		"http://[::1",
		"http://example.test/path",
		"HTTPS://user:pass@example.test:8443/v1/items?secret=abc&page=2#frag",
		"postgres://admin:supersecret@db.internal:5432/quivr?sslmode=require",
		"redis+tls://:onlypass@cache.local/0#section",
		"s3://bucket.local/key?X-Amz-Signature=sig",
		"https://example.test/empty-query?",
		"two urls https://u:p@a.test/x?q=1 and http://b.test/y#z done",
		"https://u:p@a.test/x?q=1 token=inline-secret",
		"url with secret https://user:sentinel-secret-123@example.test/p?k=db-pass-999",
		// Secret assignments: every keyword, delimiter, quoting style, and case
		"authorization=abc",
		"Authorization: Bearer tok123 extra-tail",
		"AUTHORIZATION : 'quoted-auth'",
		`"authorization": "Bearer tok123"`,
		`"my authorization header" = "tok123"`,
		`'my_authorization' : 'tok123'`,
		"password=plainpass",
		"PASSWORD : plainpass",
		"db.user-password=my-secret, next=ok",
		`{"password":"escaped-\"secret-value","other":"keep"}`,
		`{'password':'escaped-\'secret-value'}`,
		"token=t",
		"access_token=abc123; expires=60",
		"x-refresh.token = [REDACTED]",
		`{"access_token":"tok-val","id":"safe"}`,
		"secret=mysecret",
		"client_secret: \"my-secret\"}",
		"credential=credval",
		"aws.credential=credval]",
		"apikey=k1",
		"api-key=k2",
		"api_key=k3",
		"Api-Key: k4",
		"API_KEY = k5",
		"my_api_key_id=k6",
		"privatekey=pk1",
		"private-key=pk2",
		"private_key=pk3",
		"PRIVATE-KEY: pk4",
		"rsa_private_key = \"-----BEGIN-----\\nbody\"",
		"cookie=c1",
		"Cookie: session=abc; theme=dark",
		"cookie:",
		"Authorization: ",
		"Set-Cookie: sid=123; HttpOnly; Secure",
		"set_cookie=sid=123; Path=/",
		"setcookie: sid=123",
		`"set-cookie": "sid=123; Secure"`,
		`"cookie": "a=1; b=2"`,
		"secret=abc; cookie:",
		"secret=abc\nAuthorization: Bearer xyz\nnext=safe",
		"Authorization: Bearer xyz\r\npassword=abc\r\nnext=safe",
		"Set-Cookie: a=1\nSet-Cookie: b=2",
		// Unicode RE2 (?i) case-folding edge cases (U+212A Kelvin sign 'K' -> 'k', U+017F long s 'ſ' -> 's')
		"to\u212aen=unicode-token",
		"api_\u212aey=unicode-apikey",
		"api-\u212aey=unicode-apikey-dash",
		"api\u212aey=unicode-apikey-compact",
		"private_\u212aey=unicode-privkey",
		"coo\u212aie: session=unicode-cookie",
		"set-coo\u212aie: sid=unicode-set-cookie",
		"pa\u017f\u017fword=unicode-password",
		"pas\u017fword=unicode-password-mixed",
		"\u017fecret=unicode-secret",
		"password=ascii-first; coo\u212aie: unicode-second",
		"café: safe-utf8-value",
		"héllo password=utf8-before",
		"safe: café",
	}

	for _, secrets := range secretSets {
		norm := normalizeSecrets(secrets)
		s := newSanitizer(secrets)
		for _, in := range inputs {
			got := s.sanitizeString(in)
			want := legacySanitizeString(norm, in)
			if got != want {
				t.Errorf("secrets=%q input=%q\n got: %q\nwant: %q", secrets, in, got, want)
			}
		}
	}
}

func TestSanitizeStringSinglePassReplacerDoesNotCorruptRedactedSentinel(t *testing.T) {
	s := newSanitizer([]string{"my-full-secret-token", "REDACTED"})
	if got, want := s.sanitizeString("val=my-full-secret-token"), "val=[REDACTED]"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got, want := s.sanitizeString("literal REDACTED word"), "literal [REDACTED] word"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSanitizeStringManySecretsThresholdParity(t *testing.T) {
	// Exercise > 32 secrets path in sanitizeString.
	secrets := make([]string, 40)
	for i := range secrets {
		secrets[i] = "bulk-secret-value-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
	}
	norm := normalizeSecrets(secrets)
	s := newSanitizer(secrets)
	cases := []string{
		"short",
		"a completely benign message longer than all secrets without any match",
		"contains " + secrets[0] + " and " + secrets[39] + " together",
		"url https://u:p@example.test/?s=" + secrets[17] + " token=inline",
	}
	for _, in := range cases {
		if got, want := s.sanitizeString(in), legacySanitizeString(norm, in); got != want {
			t.Errorf("input=%q: got %q, want %q", in, got, want)
		}
	}
}

func TestSensitiveKeyParityAndZeroAllocs(t *testing.T) {
	keys := []string{
		"",
		" ",
		"\t\n\r ",
		"id",
		"msg",
		"ts",
		"status",
		"method",
		"duration_ms",
		"request_id",
		"trace_id",
		"span_id",
		"HTTPStatusCode",
		// Exemptions (must return false)
		"api_key_id",
		"api-key-id",
		"API_KEY_ID",
		"API-KEY-ID",
		"  api_key_id \t\n",
		"credential_deposits",
		"credential-deposits",
		"CREDENTIAL_DEPOSITS",
		"  credential-deposits  ",
		"\u00a0api_key_id\u00a0",
		"\u00a0credential_deposits\u00a0",
		// Near-miss exemptions (must return true)
		"api__key_id",
		"api--key-id",
		"apikeyid",
		"my_api_key_id",
		"api_key_id_extra",
		"credential_deposits_secret",
		"my_credential_deposits",
		"credential__deposits",
		// Every sensitive term in varied forms
		"authorization",
		"Authorization",
		"proxy-authorization",
		"password",
		"db_password",
		"db-Pass-Word",
		"token",
		"access_token",
		"x-csrf-token",
		"secret",
		"client_secret",
		"webhook-secret-key",
		"credential",
		"user_credentials",
		"configuration",
		"provider_configuration",
		"apikey",
		"api_key",
		"api-key",
		"X-API-Key",
		"privatekey",
		"private_key",
		"private-key",
		"rsaPrivateKey",
		"cookie",
		"set-cookie",
		"Set_Cookie",
		"  \tSeCrEt\n ",
		// Length boundaries around 64-byte stack buffer
		strings.Repeat("a", 63),
		strings.Repeat("a", 64),
		strings.Repeat("a", 65),
		strings.Repeat("a", 58) + "secret", // 64
		strings.Repeat("a", 59) + "secret", // 65
		"   " + strings.Repeat("a", 58) + "secret   ",
		strings.Repeat("x", 70) + "_api_key",
		strings.Repeat("x", 80),
		// Non-ASCII / Unicode keys
		"\u00a0secret\u00a0",
		"api_\u212aey",
		"to\u212aen",
		"café",
		"données_utilisateur",
		"\u0130d",
	}

	for _, k := range keys {
		got := sensitiveKey(k)
		want := legacySensitiveKey(k)
		if got != want {
			t.Errorf("sensitiveKey(%q) = %v, want %v", k, got, want)
		}
	}

	// Verify 0 allocations on ASCII fast path (<= 64 bytes).
	for _, k := range []string{"request_duration_ms", "HTTPStatusCode", "api_key_id", "credential-deposits", "X-API-Key", "db-Pass-Word"} {
		allocs := testing.AllocsPerRun(100, func() {
			_ = sensitiveKey(k)
		})
		if allocs != 0 {
			t.Errorf("sensitiveKey(%q) allocated %.1f allocs/op, want 0", k, allocs)
		}
	}
}

func TestErrorKeyParityAndZeroAllocs(t *testing.T) {
	keys := []string{
		"",
		" ",
		"e",
		"er",
		"err",
		"ERR",
		"  err\t",
		"error",
		"Error",
		"errors",
		"ERRORS",
		"cause",
		"Cause",
		"causes",
		"exception",
		"Exception",
		"exceptions",
		"EXCEPTIONS",
		"db_error",
		"DB_ERROR",
		"upstream.error",
		"upstream.ERROR",
		"  upstream_error\n",
		"_error",
		".error",
		"foo-error",
		"error_code",
		"errors_total",
		"method",
		"status",
		"\u00a0err\u00a0",
		"\u00a0db_error\u00a0",
		"café_error",
		"café",
		"err\u212a",
	}

	for _, k := range keys {
		got := errorKey(k)
		want := legacyErrorKey(k)
		if got != want {
			t.Errorf("errorKey(%q) = %v, want %v", k, got, want)
		}
	}

	for _, k := range []string{"method", "HTTPStatusCode", "Error", "db_error", "upstream.ERROR"} {
		allocs := testing.AllocsPerRun(100, func() {
			_ = errorKey(k)
		})
		if allocs != 0 {
			t.Errorf("errorKey(%q) allocated %.1f allocs/op, want 0", k, allocs)
		}
	}
}

func TestSafeHandlerEndToEndParity(t *testing.T) {
	const (
		secret1 = "sentinel-secret-alpha-123"
		secret2 = "sentinel-secret-beta-456"
	)
	opts := Options{
		Level:       "debug",
		Service:     "engine",
		Version:     "v1.2.3",
		Instance:    "node-1:42",
		Environment: "prod",
		Secrets:     []string{secret1, secret2},
	}

	var optBuf, legBuf bytes.Buffer
	optLogger, err := New(&optBuf, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	legLogger, err := newLegacyLogger(&legBuf, opts)
	if err != nil {
		t.Fatalf("newLegacyLogger: %v", err)
	}

	ts := time.Date(2026, 10, 6, 12, 34, 56, 789000000, time.UTC)
	traceIDBytes := trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	spanIDBytes := trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceIDBytes,
		SpanID:  spanIDBytes,
	})
	ctxWithBoth := trace.ContextWithSpanContext(WithRequestID(context.Background(), "req-"+secret1), sc)
	ctxPlain := context.Background()

	emit := func(l *slog.Logger) {
		runRecord := func(h slog.Handler, ctx context.Context, msg string, attrs ...slog.Attr) {
			rec := slog.NewRecord(ts, slog.LevelInfo, msg, 0)
			rec.AddAttrs(attrs...)
			if err := h.Handle(ctx, rec); err != nil {
				t.Fatalf("Handle: %v", err)
			}
		}

		// 1. Plain ungrouped record with rich attrs, Diagnostic exemption, errors, URLs, headers.
		runRecord(l.Handler(), ctxPlain,
			"request "+secret1+" https://user:pass@example.test/v1?secret="+secret2+"#frag",
			slog.String("method", "POST"),
			slog.Int("status", 200),
			slog.Bool("ok", true),
			slog.Float64("ratio", 0.75),
			slog.Duration("dur", 15*time.Millisecond),
			slog.Time("at", ts),
			slog.String("api_key_id", "fp-safe-01"),
			slog.Bool("credential_deposits", true),
			slog.Any("diag", Diagnostic(secret1)), // Diagnostic MUST survive coincidental secret match!
			slog.Any("nil_val", nil),
			slog.Any("opaque_map", map[string]string{"k": "v"}),
			slog.Any("valuer", secretLogValuer{secret: secret2}),
			slog.Any("service", errors.New("raw error on envelope key")),
			slog.Any("error", errors.New("boom "+secret1)),
			slog.String("db_error", "sql fail"),
			slog.String("header", "Authorization: Bearer secret-bearer trailing"),
			slog.String("cookie_hdr", "Set-Cookie: sid=xyz; HttpOnly"),
			slog.String("json_blob", `{"password":"p","apiKey":"k"}`),
			slog.String("version", "dep-v9"),
			slog.String("trace_id", "spoofed-trace"),
			slog.String("span_id", "spoofed-span"),
			slog.Attr{},
			slog.Group("nested",
				slog.String("safe", "value "+secret2),
				slog.String("token", "nope"),
				slog.Any("err_val", errors.New("inner err")),
				slog.Any("service", errors.New("inner service err")),
				slog.Any("diag_inner", Diagnostic(secret2)),
			),
		)

		// 2. Context with RequestID + Trace/Span + pre-attached With() attrs + conflicting request_id inside group.
		withL := l.With(
			"component", "httpapi",
			"request_id", "stale-req",
			"trace_id", "stale-trace",
			"secret_cfg", secret1,
			slog.Group("ctx_grp", slog.String("request_id", "nested-stale"), slog.String("keep", "yes")),
		)
		runRecord(withL.Handler(), ctxWithBoth, "handled request",
			slog.String("request_id", "override-attempt"),
			slog.String("path", "/v0/search"),
		)

		// 3. Safe group + nested group.
		grpL := l.WithGroup("worker").With("task", "ingest").WithGroup("sub")
		runRecord(grpL.Handler(), ctxWithBoth, "grouped work",
			slog.String("item", "doc-1"),
			slog.String("password", "hidden"),
		)

		// 4. Sensitive group name must redact all nested attrs.
		sensGrpL := l.WithGroup("credentials")
		runRecord(sensGrpL.Handler(), ctxPlain, "sensitive group",
			slog.String("visible_name", "must-redact"),
			slog.Int("count", 42),
		)

		// 5. Empty group with no attrs.
		runRecord(l.WithGroup("empty_grp").Handler(), ctxPlain, "empty group")
	}

	emit(optLogger)
	emit(legLogger)

	if optBuf.String() != legBuf.String() {
		t.Fatalf("end-to-end JSON mismatch:\n--- optimized ---\n%s\n--- legacy ---\n%s", optBuf.String(), legBuf.String())
	}
	// Spot-check Diagnostic exemption explicitly survived secret inventory.
	if !strings.Contains(optBuf.String(), `"diag":"`+secret1+`"`) {
		t.Fatalf("Diagnostic exemption failed: %s", optBuf.String())
	}
	if !strings.Contains(optBuf.String(), `"diag_inner":"`+secret2+`"`) {
		t.Fatalf("nested Diagnostic exemption failed: %s", optBuf.String())
	}
	if !strings.Contains(optBuf.String(), `"api_key_id":"fp-safe-01"`) || !strings.Contains(optBuf.String(), `"credential_deposits":true`) {
		t.Fatalf("safe metadata keys were redacted: %s", optBuf.String())
	}
}

// Paired benchmarks: legacy vs optimized.

var benchSecrets = []string{
	"sentinel-api-secret-key-9876543210",
	"postgres-super-secret-password-2026",
	"webhook-hmac-signing-secret-abcdef",
	"oauth-client-secret-token-xyz789",
	"session-encryption-master-key-0001",
}

func BenchmarkSanitizeString(b *testing.B) {
	cases := []struct {
		name  string
		input string
	}{
		{"benign_no_sep", "search completed successfully in primary index"},
		{"benign_with_colon_json", `{"status":200,"method":"GET","path":"/v0/search","latency_ms":12}`},
		{"benign_timestamp", "2026-10-06T12:00:00.123456Z"},
		{"url_redaction", "upstream https://user:pass@example.test/v1/query?token=abc#frag failed"},
		{"secret_hit_and_assignment", "upstream failed token=inline-tok key=" + benchSecrets[0]},
		{"authorization_header", "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig trailing"},
	}

	normSecrets := normalizeSecrets(benchSecrets)
	optSanitizer := newSanitizer(benchSecrets)

	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			var out string
			for b.Loop() {
				out = legacySanitizeString(normSecrets, tc.input)
			}
			_ = out
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			var out string
			for b.Loop() {
				out = optSanitizer.sanitizeString(tc.input)
			}
			_ = out
		})
	}
}

func BenchmarkSensitiveKey(b *testing.B) {
	cases := []struct {
		name string
		key  string
	}{
		{"benign_ascii", "request_duration_ms"},
		{"mixed_case_ascii", "HTTPStatusCode"},
		{"exempt_api_key_id", "api_key_id"},
		{"sensitive_ascii", "X-API-Key"},
	}

	for _, tc := range cases {
		b.Run(tc.name+"/legacy", func(b *testing.B) {
			b.ReportAllocs()
			var sink bool
			for b.Loop() {
				sink = legacySensitiveKey(tc.key)
			}
			_ = sink
		})
		b.Run(tc.name+"/optimized", func(b *testing.B) {
			b.ReportAllocs()
			var sink bool
			for b.Loop() {
				sink = sensitiveKey(tc.key)
			}
			_ = sink
		})
	}
}

func BenchmarkSafeHandlerHandle(b *testing.B) {
	opts := Options{
		Level:       "info",
		Service:     "quivr",
		Version:     "v2.25.6",
		Instance:    "node-1:1001",
		Environment: "prod",
		Secrets:     benchSecrets,
	}
	optLogger, err := New(io.Discard, opts)
	if err != nil {
		b.Fatal(err)
	}
	legLogger, err := newLegacyLogger(io.Discard, opts)
	if err != nil {
		b.Fatal(err)
	}

	ctx := WithRequestID(context.Background(), "0123456789abcdef0123456789abcdef")
	ts := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)

	b.Run("typical_access_log/legacy", func(b *testing.B) {
		h := legLogger.Handler()
		b.ReportAllocs()
		for b.Loop() {
			rec := slog.NewRecord(ts, slog.LevelInfo, "http request completed", 0)
			rec.AddAttrs(
				slog.String("method", "POST"),
				slog.String("route", "/v0/search"),
				slog.Int("status", 200),
				slog.Int64("duration_ms", 14),
				slog.String("api_key_id", "fp-0123456789ab"),
				slog.Int("bytes", 4096),
			)
			_ = h.Handle(ctx, rec)
		}
	})
	b.Run("typical_access_log/optimized", func(b *testing.B) {
		h := optLogger.Handler()
		b.ReportAllocs()
		for b.Loop() {
			rec := slog.NewRecord(ts, slog.LevelInfo, "http request completed", 0)
			rec.AddAttrs(
				slog.String("method", "POST"),
				slog.String("route", "/v0/search"),
				slog.Int("status", 200),
				slog.Int64("duration_ms", 14),
				slog.String("api_key_id", "fp-0123456789ab"),
				slog.Int("bytes", 4096),
			)
			_ = h.Handle(ctx, rec)
		}
	})

	b.Run("small_event_no_groups/legacy", func(b *testing.B) {
		h := legLogger.Handler()
		b.ReportAllocs()
		for b.Loop() {
			rec := slog.NewRecord(ts, slog.LevelInfo, "batch committed", 0)
			rec.AddAttrs(
				slog.String("index", "docs"),
				slog.Int("count", 32),
				slog.String("state", "ready"),
			)
			_ = h.Handle(context.Background(), rec)
		}
	})
	b.Run("small_event_no_groups/optimized", func(b *testing.B) {
		h := optLogger.Handler()
		b.ReportAllocs()
		for b.Loop() {
			rec := slog.NewRecord(ts, slog.LevelInfo, "batch committed", 0)
			rec.AddAttrs(
				slog.String("index", "docs"),
				slog.Int("count", 32),
				slog.String("state", "ready"),
			)
			_ = h.Handle(context.Background(), rec)
		}
	})

	b.Run("grouped_event/legacy", func(b *testing.B) {
		h := legLogger.WithGroup("worker").Handler()
		b.ReportAllocs()
		for b.Loop() {
			rec := slog.NewRecord(ts, slog.LevelInfo, "job finished", 0)
			rec.AddAttrs(
				slog.String("job", "reindex"),
				slog.String("stage", "embed"),
				slog.Int("items", 128),
				slog.Bool("ok", true),
			)
			_ = h.Handle(ctx, rec)
		}
	})
	b.Run("grouped_event/optimized", func(b *testing.B) {
		h := optLogger.WithGroup("worker").Handler()
		b.ReportAllocs()
		for b.Loop() {
			rec := slog.NewRecord(ts, slog.LevelInfo, "job finished", 0)
			rec.AddAttrs(
				slog.String("job", "reindex"),
				slog.String("stage", "embed"),
				slog.Int("items", 128),
				slog.Bool("ok", true),
			)
			_ = h.Handle(ctx, rec)
		}
	})
}
