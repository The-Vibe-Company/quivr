package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

// legacyIsConnectorAPIPath preserves the pre-optimization implementation for
// parity tests and paired before/after benchmarks.
func legacyIsConnectorAPIPath(path string) bool {
	if !strings.HasPrefix(path, "/v0/connectors/") {
		return false
	}
	parts := strings.SplitN(strings.TrimPrefix(path, "/v0/connectors/"), "/", 3)
	return len(parts) >= 2 && parts[1] == "api"
}

// legacyScopeDigest preserves the pre-optimization json.Marshal implementation
// for byte-for-byte parity tests and paired before/after benchmarks.
func legacyScopeDigest(s corpus.Scope) string {
	s.ActorID = ""
	s.VisibilityMode = ""
	s.Actions = append([]string{}, s.Actions...)
	s.Corpora = append([]string{}, s.Corpora...)
	sort.Strings(s.Actions)
	sort.Strings(s.Corpora)
	b, _ := json.Marshal(s)
	if s.Principals != nil {
		principals, _ := json.Marshal(s.Principals)
		b = append(b, principals...)
	}
	h := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// legacyReadPayload preserves the pre-optimization mime.ParseMediaType +
// io.ReadAll implementation for parity tests and paired before/after benchmarks.
func legacyReadPayload(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeError(w, publicerr.UnsupportedMediaType, nil)
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	payload, err := io.ReadAll(r.Body)
	if err != nil {
		var large *http.MaxBytesError
		deadline, hasDeadline := r.Context().Deadline()
		if errors.As(err, &large) {
			writeError(w, publicerr.RequestTooLarge, nil)
		} else if r.Method == "POST" && r.URL.Path == "/v0/records/batch" &&
			(r.Context().Err() != nil || hasDeadline && !time.Now().Before(deadline)) {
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

func TestIsConnectorAPIPathParity(t *testing.T) {
	cases := []string{
		"",
		"/",
		"/v0/search",
		"/v0/records/batch",
		"/v0/connectors",
		"/v0/connectors/",
		"/v0/connectors/conn-1",
		"/v0/connectors/conn-1/",
		"/v0/connectors/conn-1/api",
		"/v0/connectors/conn-1/api/",
		"/v0/connectors/conn-1/api/v1/sync",
		"/v0/connectors/conn-1/api/a/b/c",
		"/v0/connectors/conn-1/ap",
		"/v0/connectors/conn-1/apix",
		"/v0/connectors/conn-1/apix/sub",
		"/v0/connectors/conn-1/API",
		"/v0/connectors/conn-1/API/sub",
		"/v0/connectors/conn-1/webhooks",
		"/v0/connectors/conn-1/v1/api",
		"/v0/connectors/conn-1//api",
		"/v0/connectors//api",
		"/v0/connectors//api/",
		"/v0/connectors//api/sub",
		"/v0/connectors///api",
		"/v0/connectors/conn-1/api?foo=bar",
		"/v1/connectors/conn-1/api",
		"v0/connectors/conn-1/api",
	}
	for _, path := range cases {
		want := legacyIsConnectorAPIPath(path)
		got := isConnectorAPIPath(path)
		if got != want {
			t.Fatalf("isConnectorAPIPath(%q) = %t, want %t", path, got, want)
		}
	}
}

func TestScopeDigestStructSchemaGuard(t *testing.T) {
	typ := reflect.TypeOf(corpus.Scope{})
	type fieldSpec struct {
		name string
		tag  string
	}
	want := []fieldSpec{
		{"Organization", "organization"},
		{"VisibilityMode", "visibility_mode,omitempty"},
		{"Principals", "-"},
		{"ActorID", "actor_id,omitempty"},
		{"Actions", "actions"},
		{"Corpora", "corpora"},
	}
	if typ.NumField() != len(want) {
		t.Fatalf("corpus.Scope field count changed: got %d, want %d; update scopeDigest to preserve parity", typ.NumField(), len(want))
	}
	for i, w := range want {
		f := typ.Field(i)
		if f.Name != w.name || f.Tag.Get("json") != w.tag {
			t.Fatalf("corpus.Scope field[%d] = (%s, json:%q), want (%s, json:%q); update scopeDigest", i, f.Name, f.Tag.Get("json"), w.name, w.tag)
		}
	}
}

func TestScopeDigestParityEdgeCases(t *testing.T) {
	var allBytes [256]byte
	for i := range allBytes {
		allBytes[i] = byte(i)
	}
	allBytesStr := string(allBytes[:])

	manyUnsorted := make([]string, 32)
	for i := range manyUnsorted {
		manyUnsorted[i] = fmt.Sprintf("item-%02d", 31-i)
	}

	largeCorpora := make([]string, 120)
	for i := range largeCorpora {
		largeCorpora[i] = fmt.Sprintf("corpus-%03d-<tag>&\"%d\"", 119-i, i)
	}
	largePrincipals := make([]string, 80)
	for i := range largePrincipals {
		largePrincipals[i] = fmt.Sprintf("user:%03d@example.org", i)
	}

	cases := []struct {
		name  string
		scope corpus.Scope
	}{
		{
			name:  "zero value nil slices",
			scope: corpus.Scope{},
		},
		{
			name: "empty non-nil slices without principals",
			scope: corpus.Scope{
				Organization: "",
				Actions:      []string{},
				Corpora:      []string{},
				Principals:   nil,
			},
		},
		{
			name: "empty non-nil principals distinct from nil",
			scope: corpus.Scope{
				Organization: "org-1",
				Actions:      []string{"corpus:read"},
				Corpora:      []string{"*"},
				Principals:   []string{},
			},
		},
		{
			name: "actor and visibility mode ignored",
			scope: corpus.Scope{
				Organization:   "org-1",
				VisibilityMode: "enforced",
				ActorID:        "actor-secret-\x00\u2028",
				Actions:        []string{"corpus:read"},
				Corpora:        []string{"c1"},
				Principals:     []string{"u:b", "u:a"},
			},
		},
		{
			name: "unsorted small within stack buffer",
			scope: corpus.Scope{
				Organization: "org-acme",
				Actions:      []string{"search:run", "corpus:list", "record:write", "corpus:read"},
				Corpora:      []string{"c3", "c1", "c2"},
				Principals:   []string{"grp:z", "grp:a", "usr:m"},
			},
		},
		{
			name: "unsorted exact stack cap 16",
			scope: corpus.Scope{
				Organization: "org-16",
				Actions:      slices.Clone(manyUnsorted[:16]),
				Corpora:      slices.Clone(manyUnsorted[16:]),
			},
		},
		{
			name: "unsorted above stack cap 32",
			scope: corpus.Scope{
				Organization: "org-32",
				Actions:      slices.Clone(manyUnsorted),
				Corpora:      slices.Clone(manyUnsorted),
			},
		},
		{
			name: "all 256 byte values in every field",
			scope: corpus.Scope{
				Organization: allBytesStr,
				Actions:      []string{allBytesStr, "b", "a"},
				Corpora:      []string{"z", allBytesStr},
				Principals:   []string{allBytesStr},
			},
		},
		{
			name: "json and html escapes plus unicode separators and invalid utf8",
			scope: corpus.Scope{
				Organization: "org<script>&\"\\/\b\f\n\r\t\x00\x01\x1f\x7f\u2028\u2029\ufffd",
				Actions: []string{
					"cafe\u0301",
					"日本語🚀",
					"bad-\xff-\x80-\xc0\xaf-\xed\xa0\x80-\xe2\x80-\xf4\x90\x80\x80",
					"sep-\u2028-and-\u2029-end",
				},
				Corpora: []string{
					`quote"slash\lt<gt>amp&`,
					"\x00\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x1e\x1f",
				},
				Principals: []string{
					"p\u2028",
					"p\u2029",
					"p\xfe\xff",
				},
			},
		},
		{
			name: "large scope spilling past 512 byte stack buffer",
			scope: corpus.Scope{
				Organization: "org-large-streaming",
				Actions:      []string{"corpus:read", "corpus:list", "record:read", "search:run"},
				Corpora:      largeCorpora,
				Principals:   largePrincipals,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origActions := slices.Clone(tc.scope.Actions)
			origCorpora := slices.Clone(tc.scope.Corpora)
			origPrincipals := slices.Clone(tc.scope.Principals)

			want := legacyScopeDigest(tc.scope)
			got := scopeDigest(tc.scope)
			if got != want {
				t.Fatalf("scopeDigest mismatch:\n got: %s\nwant: %s", got, want)
			}
			if !slices.Equal(tc.scope.Actions, origActions) {
				t.Fatalf("scopeDigest mutated Actions: got %v, want %v", tc.scope.Actions, origActions)
			}
			if !slices.Equal(tc.scope.Corpora, origCorpora) {
				t.Fatalf("scopeDigest mutated Corpora: got %v, want %v", tc.scope.Corpora, origCorpora)
			}
			if !slices.Equal(tc.scope.Principals, origPrincipals) {
				t.Fatalf("scopeDigest mutated Principals: got %v, want %v", tc.scope.Principals, origPrincipals)
			}
		})
	}

	// Verify nil vs empty slice semantics explicitly.
	nilBase := corpus.Scope{Organization: "org", Actions: nil, Corpora: nil, Principals: nil}
	emptyBase := corpus.Scope{Organization: "org", Actions: []string{}, Corpora: []string{}, Principals: nil}
	emptyPrincipals := corpus.Scope{Organization: "org", Actions: []string{}, Corpora: []string{}, Principals: []string{}}
	if scopeDigest(nilBase) != scopeDigest(emptyBase) {
		t.Fatal("nil and empty Actions/Corpora must hash identically")
	}
	if scopeDigest(emptyBase) == scopeDigest(emptyPrincipals) {
		t.Fatal("nil and empty non-nil Principals must hash distinctly")
	}

	// Verify every individual byte 0x00..0xFF matches json.Marshal in isolation.
	for b := 0; b < 256; b++ {
		s := corpus.Scope{Organization: string([]byte{byte(b)})}
		if got, want := scopeDigest(s), legacyScopeDigest(s); got != want {
			t.Fatalf("byte 0x%02x: got %s, want %s", b, got, want)
		}
	}

	// Exercise flush boundaries around 512 and 1024 bytes with multi-byte escapes
	// straddling the exact stack buffer edge.
	specials := []string{"\"", "\\", "\n", "\b", "\f", "<", ">", "&", "\x00", "\xff", "\u2028", "\u2029"}
	for _, padLen := range []int{470, 471, 472, 473, 474, 475, 476, 477, 478, 479, 480, 985, 986, 987, 988, 989, 990} {
		prefix := strings.Repeat("a", padLen)
		for _, sp := range specials {
			s := corpus.Scope{
				Organization: prefix + sp + "tail",
				Actions:      []string{"read"},
				Corpora:      []string{"*"},
				Principals:   []string{"u:" + sp},
			}
			if got, want := scopeDigest(s), legacyScopeDigest(s); got != want {
				t.Fatalf("boundary padLen=%d special=%q: got %s, want %s", padLen, sp, got, want)
			}
		}
	}
}

func TestScopeDigestParityRandomized(t *testing.T) {
	rng := rand.New(rand.NewPCG(34846, 2257))
	alphabet := []string{
		"a", "z", "0", "-", ":", "/", "*", " ",
		"\"", "\\", "<", ">", "&", "\b", "\f", "\n", "\r", "\t",
		"\x00", "\x01", "\x1f", "\x7f",
		"é", "中", "🚀", "\u2028", "\u2029", "\ufffd",
		"\x80", "\xff", "\xc0\xaf", "\xed\xa0\x80",
	}
	randString := func(maxParts int) string {
		n := rng.IntN(maxParts + 1)
		var b strings.Builder
		for range n {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		return b.String()
	}
	randSlice := func(maxLen, maxParts int) []string {
		switch rng.IntN(6) {
		case 0:
			return nil
		case 1:
			return []string{}
		default:
			n := rng.IntN(maxLen + 1)
			out := make([]string, n)
			for i := range out {
				out[i] = randString(maxParts)
			}
			return out
		}
	}

	for i := range 1000 {
		s := corpus.Scope{
			Organization:   randString(24),
			VisibilityMode: randString(6),
			ActorID:        randString(8),
			Actions:        randSlice(24, 12),
			Corpora:        randSlice(24, 12),
			Principals:     randSlice(16, 12),
		}
		want := legacyScopeDigest(s)
		got := scopeDigest(s)
		if got != want {
			t.Fatalf("case %d: got %s, want %s for scope %#v", i, got, want, s)
		}
	}
}

type readPayloadResult struct {
	payload []byte
	ok      bool
	status  int
	body    string
}

func runReadPayload(fn func(http.ResponseWriter, *http.Request, int64) ([]byte, bool), mkReq func() *http.Request, limit int64) readPayloadResult {
	rec := httptest.NewRecorder()
	payload, ok := fn(rec, mkReq(), limit)
	return readPayloadResult{
		payload: payload,
		ok:      ok,
		status:  rec.Code,
		body:    rec.Body.String(),
	}
}

func assertReadPayloadParity(t *testing.T, mkReq func() *http.Request, limit int64) readPayloadResult {
	t.Helper()
	want := runReadPayload(legacyReadPayload, mkReq, limit)
	got := runReadPayload(readPayload, mkReq, limit)
	if got.ok != want.ok || got.status != want.status || got.body != want.body || !bytes.Equal(got.payload, want.payload) {
		t.Fatalf("readPayload mismatch:\n got: ok=%t status=%d body=%q payload=%q\nwant: ok=%t status=%d body=%q payload=%q",
			got.ok, got.status, got.body, got.payload,
			want.ok, want.status, want.body, want.payload)
	}
	return got
}

func TestReadPayloadContentTypeParity(t *testing.T) {
	body := `{"query":"hello"}`
	cases := []struct {
		name    string
		setup   func(r *http.Request)
		wantOK  bool
		want415 bool
	}{
		{"exact application/json", func(r *http.Request) { r.Header.Set("Content-Type", "application/json") }, true, false},
		{"exact application/json charset utf-8", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8") }, true, false},
		{"uppercase charset UTF-8", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=UTF-8") }, true, false},
		{"uppercase media type", func(r *http.Request) { r.Header.Set("Content-Type", "APPLICATION/JSON") }, true, false},
		{"mixed case with params", func(r *http.Request) { r.Header.Set("Content-Type", "Application/Json; Charset=\"utf-8\"") }, true, false},
		{"no space before charset", func(r *http.Request) { r.Header.Set("Content-Type", "application/json;charset=utf-8") }, true, false},
		{"extra valid parameter", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; version=1") }, true, false},
		{"surrounding whitespace", func(r *http.Request) { r.Header.Set("Content-Type", " application/json ") }, true, false},
		{"missing header", func(r *http.Request) {}, false, true},
		{"empty header", func(r *http.Request) { r.Header.Set("Content-Type", "") }, false, true},
		{"nil header map", func(r *http.Request) { r.Header = nil }, false, true},
		{"non-canonical header key ignored", func(r *http.Request) { r.Header = http.Header{"content-type": {"application/json"}} }, false, true},
		{"text/plain rejected", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, false, true},
		{"application/problem+json rejected", func(r *http.Request) { r.Header.Set("Content-Type", "application/problem+json") }, false, true},
		{"malformed parameter rejected", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; invalid") }, false, true},
		{"duplicate conflicting parameter rejected", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8; charset=latin1") }, false, true},
		{"duplicate identical parameter accepted", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8; charset=utf-8") }, true, false},
		{"empty parameter name rejected", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; =utf-8") }, false, true},
		{"trailing semicolon accepted", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; ") }, true, false},
		{"multi value first valid", func(r *http.Request) { r.Header["Content-Type"] = []string{"application/json", "text/plain"} }, true, false},
		{"multi value first invalid", func(r *http.Request) { r.Header["Content-Type"] = []string{"text/plain", "application/json"} }, false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := assertReadPayloadParity(t, func() *http.Request {
				req := httptest.NewRequest(http.MethodPost, "/v0/search", strings.NewReader(body))
				tc.setup(req)
				return req
			}, maxRequestBytes)
			if res.ok != tc.wantOK {
				t.Fatalf("ok = %t, want %t (status=%d)", res.ok, tc.wantOK, res.status)
			}
			if tc.want415 && res.status != http.StatusUnsupportedMediaType {
				t.Fatalf("status = %d, want 415", res.status)
			}
		})
	}
}

type scriptedRead struct {
	data []byte
	err  error
}

type scriptedReader struct {
	steps []scriptedRead
	idx   int
}

func (s *scriptedReader) Read(p []byte) (int, error) {
	if s.idx >= len(s.steps) {
		return 0, io.EOF
	}
	step := s.steps[s.idx]
	if len(step.data) == 0 {
		s.idx++
		return 0, step.err
	}
	n := copy(p, step.data)
	if n < len(step.data) {
		s.steps[s.idx].data = step.data[n:]
		return n, nil
	}
	s.idx++
	return n, step.err
}

func TestReadPayloadSizingMaxBytesAndUTF8Parity(t *testing.T) {
	t.Run("exact ContentLength sizes and limit boundary", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			bodyLen       int
			contentLength int64
			limit         int64
			wantOK        bool
			wantStatus    int
		}{
			{"empty zero ContentLength", 0, 0, 128, true, http.StatusOK},
			{"1 byte exact", 1, 1, 128, true, http.StatusOK},
			{"256 bytes exact", 256, 256, 1024, true, http.StatusOK},
			{"64KB exact", 65536, 65536, maxRequestBytes, true, http.StatusOK},
			{"exact limit accepted", 128, 128, 128, true, http.StatusOK},
			{"one byte over limit rejected", 129, 129, 128, false, http.StatusRequestEntityTooLarge},
			{"unknown ContentLength within limit", 2048, -1, 4096, true, http.StatusOK},
			{"unknown ContentLength over limit", 256, -1, 128, false, http.StatusRequestEntityTooLarge},
			{"lying ContentLength too small within limit", 200, 10, 256, true, http.StatusOK},
			{"lying ContentLength too small over limit", 200, 10, 128, false, http.StatusRequestEntityTooLarge},
			{"lying ContentLength too large within limit", 24, 200, 256, true, http.StatusOK},
			{"lying ContentLength over limit but actual body small", 24, 1000, 128, true, http.StatusOK},
		} {
			t.Run(tc.name, func(t *testing.T) {
				payload := bytes.Repeat([]byte("a"), tc.bodyLen)
				res := assertReadPayloadParity(t, func() *http.Request {
					req := httptest.NewRequest(http.MethodPost, "/v0/search", io.NopCloser(bytes.NewReader(payload)))
					req.Header.Set("Content-Type", "application/json")
					req.ContentLength = tc.contentLength
					return req
				}, tc.limit)
				if res.ok != tc.wantOK {
					t.Fatalf("ok = %t, want %t", res.ok, tc.wantOK)
				}
				if !tc.wantOK && res.status != tc.wantStatus {
					t.Fatalf("status = %d, want %d", res.status, tc.wantStatus)
				}
			})
		}
	})

	t.Run("chunked partial zero-byte and final-EOF reads", func(t *testing.T) {
		res := assertReadPayloadParity(t, func() *http.Request {
			reader := &scriptedReader{steps: []scriptedRead{
				{data: []byte(`{"a":`)},
				{data: nil, err: nil},
				{data: []byte(`"héllo 🚀",`)},
				{data: []byte(`"b":123}`), err: io.EOF},
			}}
			req := httptest.NewRequest(http.MethodPost, "/v0/search", io.NopCloser(reader))
			req.Header.Set("Content-Type", "application/json; charset=utf-8")
			req.ContentLength = int64(len(`{"a":"héllo 🚀","b":123}`))
			return req
		}, maxRequestBytes)
		if !res.ok || string(res.payload) != `{"a":"héllo 🚀","b":123}` {
			t.Fatalf("unexpected chunked payload: ok=%t payload=%q", res.ok, res.payload)
		}
	})

	t.Run("UTF-8 validation parity", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			body   []byte
			wantOK bool
		}{
			{"valid ascii", []byte(`{"q":"test"}`), true},
			{"valid multibyte utf8", []byte(`{"q":"日本語 café 🚀"}`), true},
			{"invalid lone continuation", []byte(`{"q":"` + "\x80" + `"}`), false},
			{"invalid 0xff", []byte(`{"q":"` + "\xff" + `"}`), false},
			{"invalid truncated sequence", []byte(`{"q":"` + "\xe2\x82" + `"}`), false},
			{"invalid overlong encoding", []byte(`{"q":"` + "\xc0\xaf" + `"}`), false},
			{"invalid surrogate half", []byte(`{"q":"` + "\xed\xa0\x80" + `"}`), false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := assertReadPayloadParity(t, func() *http.Request {
					req := httptest.NewRequest(http.MethodPost, "/v0/search", bytes.NewReader(tc.body))
					req.Header.Set("Content-Type", "application/json")
					return req
				}, maxRequestBytes)
				if res.ok != tc.wantOK {
					t.Fatalf("ok = %t, want %t", res.ok, tc.wantOK)
				}
			})
		}
	})

	t.Run("read error and deadline error precedence parity", func(t *testing.T) {
		ioErr := errors.New("connection reset")

		// Generic read error -> 400 malformed_json
		assertReadPayloadParity(t, func() *http.Request {
			reader := &scriptedReader{steps: []scriptedRead{{data: []byte(`{"a":`), err: ioErr}}}
			req := httptest.NewRequest(http.MethodPost, "/v0/search", io.NopCloser(reader))
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = 64
			return req
		}, maxRequestBytes)

		// Batch route with expired deadline -> 503 content_unavailable
		assertReadPayloadParity(t, func() *http.Request {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			t.Cleanup(cancel)
			reader := &scriptedReader{steps: []scriptedRead{{data: []byte(`{`), err: ioErr}}}
			req := httptest.NewRequest(http.MethodPost, "/v0/records/batch", io.NopCloser(reader)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			req.ContentLength = 64
			return req
		}, maxBatchBytes)

		// Subscription preview route with expired deadline + invalid UTF-8 -> preview_deadline_exceeded
		assertReadPayloadParity(t, func() *http.Request {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			t.Cleanup(cancel)
			req := httptest.NewRequest(http.MethodPost, "/v0/subscription-previews", bytes.NewReader([]byte("\xff"))).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			return req
		}, maxRequestBytes)
	})
}

func BenchmarkIsConnectorAPIPath(b *testing.B) {
	cases := []struct {
		name string
		path string
	}{
		{"match_short", "/v0/connectors/conn-123/api"},
		{"match_nested", "/v0/connectors/conn-123/api/v1/sync/status"},
		{"non_connector_route", "/v0/search"},
		{"connector_non_api", "/v0/connectors/conn-123/instances"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.Run("legacy", func(b *testing.B) {
				b.ReportAllocs()
				var sink bool
				for range b.N {
					sink = legacyIsConnectorAPIPath(tc.path)
				}
				_ = sink
			})
			b.Run("optimized", func(b *testing.B) {
				b.ReportAllocs()
				var sink bool
				for range b.N {
					sink = isConnectorAPIPath(tc.path)
				}
				_ = sink
			})
		})
	}
}

func BenchmarkScopeDigest(b *testing.B) {
	largeCorpora := make([]string, 80)
	for i := range largeCorpora {
		largeCorpora[i] = fmt.Sprintf("corpus-%03d", 79-i)
	}
	largePrincipals := make([]string, 40)
	for i := range largePrincipals {
		largePrincipals[i] = fmt.Sprintf("user:%03d@example.org", i)
	}

	cases := []struct {
		name  string
		scope corpus.Scope
	}{
		{
			name: "typical_sorted",
			scope: corpus.Scope{
				Organization:   "org-0192837465",
				VisibilityMode: "enforced",
				ActorID:        "actor-1",
				Actions:        []string{"corpus:list", "corpus:read", "record:read", "search:run"},
				Corpora:        []string{"corpus-a", "corpus-b", "corpus-c"},
			},
		},
		{
			name: "typical_unsorted",
			scope: corpus.Scope{
				Organization: "org-0192837465",
				Actions:      []string{"search:run", "corpus:read", "record:read", "corpus:list"},
				Corpora:      []string{"corpus-c", "corpus-a", "corpus-b"},
			},
		},
		{
			name: "with_principals",
			scope: corpus.Scope{
				Organization: "org-0192837465",
				Actions:      []string{"corpus:list", "corpus:read", "record:read", "search:run"},
				Corpora:      []string{"*"},
				Principals:   []string{"user:alice", "group:eng", "group:platform"},
			},
		},
		{
			name: "escaped_strings",
			scope: corpus.Scope{
				Organization: `org<"acme">&\prod`,
				Actions:      []string{"search:run", "corpus:read"},
				Corpora:      []string{"corpus/a<1>", "corpus/b&2"},
				Principals:   []string{"user:alice<ops>", "group:r&d"},
			},
		},
		{
			name: "large_spill",
			scope: corpus.Scope{
				Organization: "org-enterprise-01",
				Actions:      []string{"corpus:list", "corpus:read", "record:list", "record:read", "search:run"},
				Corpora:      largeCorpora,
				Principals:   largePrincipals,
			},
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.Run("legacy", func(b *testing.B) {
				b.ReportAllocs()
				var sink string
				for range b.N {
					sink = legacyScopeDigest(tc.scope)
				}
				_ = sink
			})
			b.Run("optimized", func(b *testing.B) {
				b.ReportAllocs()
				var sink string
				for range b.N {
					sink = scopeDigest(tc.scope)
				}
				_ = sink
			})
		})
	}
}

type payloadBenchResponseWriter struct {
	header http.Header
}

func (w *payloadBenchResponseWriter) Header() http.Header         { return w.header }
func (w *payloadBenchResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *payloadBenchResponseWriter) WriteHeader(int)             {}

func makeBenchJSONBody(targetSize int) []byte {
	prefix := `{"query":"`
	suffix := `","limit":20}`
	pad := targetSize - len(prefix) - len(suffix)
	if pad < 0 {
		pad = 0
	}
	out := make([]byte, 0, targetSize)
	out = append(out, prefix...)
	for range pad {
		out = append(out, 'a')
	}
	out = append(out, suffix...)
	return out
}

func BenchmarkReadPayload(b *testing.B) {
	cases := []struct {
		name          string
		contentType   string
		body          []byte
		contentLength int64 // 0 means use len(body)
	}{
		{"json_256B", "application/json", makeBenchJSONBody(256), 0},
		{"json_charset_4KB", "application/json; charset=utf-8", makeBenchJSONBody(4096), 0},
		{"json_64KB", "application/json", makeBenchJSONBody(65536), 0},
		{"json_256KB", "application/json", makeBenchJSONBody(262144), 0},
		{"fallback_uppercase_4KB", "APPLICATION/JSON; Charset=UTF-8", makeBenchJSONBody(4096), 0},
		{"chunked_unknown_4KB", "application/json", makeBenchJSONBody(4096), -1},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			runBench := func(b *testing.B, fn func(http.ResponseWriter, *http.Request, int64) ([]byte, bool)) {
				w := &payloadBenchResponseWriter{header: make(http.Header, 2)}
				req := httptest.NewRequest(http.MethodPost, "/v0/search", nil)
				req.Header.Set("Content-Type", tc.contentType)
				var reader bytes.Reader
				body := io.NopCloser(&reader)
				cl := tc.contentLength
				if cl == 0 {
					cl = int64(len(tc.body))
				}
				b.SetBytes(int64(len(tc.body)))
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					reader.Reset(tc.body)
					req.Body = body
					req.ContentLength = cl
					payload, ok := fn(w, req, maxRequestBytes)
					if !ok || len(payload) != len(tc.body) {
						b.Fatalf("unexpected result: ok=%t len=%d", ok, len(payload))
					}
				}
			}
			b.Run("legacy", func(b *testing.B) { runBench(b, legacyReadPayload) })
			b.Run("optimized", func(b *testing.B) { runBench(b, readPayload) })
		})
	}
}
