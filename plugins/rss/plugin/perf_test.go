package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestFeedCachesSeparatePublicAndPrivateTransports(t *testing.T) {
	f := newFeed()
	pub1 := f.transport(false)
	pub2 := f.transport(false)
	priv1 := f.transport(true)
	priv2 := f.transport(true)

	if pub1 == nil || priv1 == nil {
		t.Fatal("transports must be initialized")
	}
	if pub1 != pub2 {
		t.Fatal("public transport was not cached across calls")
	}
	if priv1 != priv2 {
		t.Fatal("private transport was not cached across calls")
	}
	if pub1 == priv1 {
		t.Fatal("public and private transports must be distinct instances")
	}
	for name, tr := range map[string]*http.Transport{"public": pub1, "private": priv1} {
		if tr.DisableKeepAlives {
			t.Errorf("%s transport disabled keep-alives", name)
		}
		if tr.IdleConnTimeout != 30*time.Second {
			t.Errorf("%s IdleConnTimeout = %v, want 30s", name, tr.IdleConnTimeout)
		}
		if tr.MaxIdleConnsPerHost != 4 {
			t.Errorf("%s MaxIdleConnsPerHost = %d, want 4", name, tr.MaxIdleConnsPerHost)
		}
		if tr.Proxy != nil {
			t.Errorf("%s Proxy must be nil", name)
		}
	}
}

func TestFeedReusesKeepAliveConnections(t *testing.T) {
	doc := testdata(t, "rss2.xml")
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, doc)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	f := newFeed()
	t.Cleanup(func() {
		f.transport(true).CloseIdleConnections()
	})

	// First fetch gets 200 OK; subsequent fetches get 304 and 200 over the same TCP socket.
	first, err := rssFetch(t, f, cfg(srv.URL, `,"honor_ttl":false`), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := rssFetch(t, f, cfg(srv.URL, `,"honor_ttl":false`), "", cp(first)); err != nil {
			t.Fatalf("304 poll %d: %v", i, err)
		}
		if _, err := rssFetch(t, f, cfg(srv.URL, `,"honor_ttl":false`), "", nil); err != nil {
			t.Fatalf("200 poll %d: %v", i, err)
		}
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("opened %d TCP connections across 9 sequential requests, want 1", got)
	}
}

func TestPooledTransportPreservesSSRFAcrossMixedPrivateAndPublicCalls(t *testing.T) {
	srv := newFeedServer(t, testdata(t, "rss2.xml"))
	f := newFeed()
	t.Cleanup(func() {
		f.transport(false).CloseIdleConnections()
		f.transport(true).CloseIdleConnections()
	})

	// Warm an idle loopback connection in f.privateTransport first.
	if _, err := f.Fetch(context.Background(), request(t, allowPrivate, cfg(srv.URL, `,"honor_ttl":false`), "", nil, testNow)); err != nil {
		t.Fatalf("private fetch failed: %v", err)
	}

	// Default (public-only) calls on the SAME feed instance must still refuse loopback.
	for _, conf := range []string{`{}`, `null`, `{"allow_private_addresses":false}`} {
		_, err := f.Fetch(context.Background(), request(t, conf, cfg(srv.URL, `,"honor_ttl":false`), "", nil, testNow))
		if got := errorOf(err); got.Class != quivrplugin.ClassSource || got.Code != "address_not_allowed" {
			t.Fatalf("config %s: got %v, want source/address_not_allowed", conf, err)
		}
	}

	// Concurrent mixed calls under -race must never leak the private pool to public callers.
	const workers = 8
	const iters = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		allow := w%2 == 0
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				conf := `{}`
				if allow {
					conf = allowPrivate
				}
				_, err := f.Fetch(context.Background(), request(t, conf, cfg(srv.URL, `,"honor_ttl":false`), "", nil, testNow))
				if allow {
					if err != nil {
						errCh <- fmt.Errorf("allowPrivate fetch failed: %w", err)
					}
				} else {
					if got := errorOf(err); got.Class != quivrplugin.ClassSource || got.Code != "address_not_allowed" {
						errCh <- fmt.Errorf("public fetch got %v, want address_not_allowed", err)
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Only the initial warm-up + (workers/2)*iters allowed calls may have reached the server.
	wantRequests := 1 + (workers/2)*iters
	srv.mu.Lock()
	gotRequests := len(srv.paths)
	srv.mu.Unlock()
	if gotRequests != wantRequests {
		t.Fatalf("server received %d requests, want %d", gotRequests, wantRequests)
	}
}

func TestCheckRedirectRefusesPrivateAddressSSRF(t *testing.T) {
	mustReq := func(raw string) *http.Request {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Request{URL: u}
	}

	viaHTTPS := []*http.Request{mustReq("https://feeds.example.org/rss")}
	pubCheck := checkRedirect(configuration{AllowPrivateAddresses: false}, &feedCredential{Token: "tok"})

	refusedTargets := []string{
		"https://127.0.0.1/secret",
		"https://127.0.0.1:8443/secret",
		"https://[::1]/secret",
		"https://[::1]:8443/secret",
		"https://10.0.0.1/internal",
		"https://172.16.0.1/internal",
		"https://192.168.1.1/internal",
		"https://169.254.169.254/latest/meta-data/",
		"https://100.64.0.1/cgnat",
		"https://[::ffff:127.0.0.1]/mapped",
		"https://0.0.0.0/zero",
	}
	for _, target := range refusedTargets {
		err := pubCheck(mustReq(target), viaHTTPS)
		if !errors.Is(err, errAddressRefused) {
			t.Errorf("redirect to %s: got %v, want errAddressRefused", target, err)
		}
	}

	// Public literal IP and public hostname pass CheckRedirect (hostname is checked on dial by refusePrivate).
	for _, allowed := range []string{"https://93.184.216.34/feed", "https://feeds.example.net/feed"} {
		if err := pubCheck(mustReq(allowed), viaHTTPS); err != nil {
			t.Errorf("redirect to %s: unexpected error %v", allowed, err)
		}
	}

	// HTTPS -> HTTP downgrade with credentials is still refused.
	if err := pubCheck(mustReq("http://feeds.example.net/feed"), viaHTTPS); !errors.Is(err, errInsecureRedirect) {
		t.Errorf("https->http downgrade: got %v, want errInsecureRedirect", err)
	}

	// Redirect count cap is preserved.
	tooMany := make([]*http.Request, maxRedirects+1)
	for i := range tooMany {
		tooMany[i] = viaHTTPS[0]
	}
	if err := pubCheck(mustReq("https://feeds.example.net/feed"), tooMany); !errors.Is(err, errTooManyRedirects) {
		t.Errorf("too many redirects: got %v, want errTooManyRedirects", err)
	}

	// AllowPrivateAddresses lifts private IP refusal in CheckRedirect while preserving other checks.
	privCheck := checkRedirect(configuration{AllowPrivateAddresses: true}, &feedCredential{Token: "tok"})
	if err := privCheck(mustReq("https://127.0.0.1/feed"), viaHTTPS); err != nil {
		t.Errorf("allowPrivate redirect to loopback: unexpected error %v", err)
	}
	if err := privCheck(mustReq("http://127.0.0.1/feed"), viaHTTPS); !errors.Is(err, errInsecureRedirect) {
		t.Errorf("allowPrivate https->http downgrade: got %v, want errInsecureRedirect", err)
	}

	// End-to-end: a redirect to a loopback target via a public client refuses before hitting the target.
	secret := newFeedServer(t, testdata(t, "rss2.xml"))
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, secret.URL+"/secret", http.StatusFound)
	}))
	defer redirector.Close()

	// Use the private transport ONLY for the initial hop to the local test redirector,
	// while enforcing the public checkRedirect policy on the redirect hop.
	f := newFeed()
	t.Cleanup(func() {
		f.transport(true).CloseIdleConnections()
	})
	client := &http.Client{
		Timeout:       f.effectiveTimeout(),
		Transport:     f.transport(true),
		CheckRedirect: checkRedirect(configuration{AllowPrivateAddresses: false}, nil),
	}
	resp, err := client.Get(redirector.URL)
	if resp != nil {
		resp.Body.Close()
	}
	if got := errorOf(classifyTransport(context.Background(), err)); got.Class != quivrplugin.ClassSource || got.Code != "address_not_allowed" {
		t.Fatalf("redirect to private IP: got %v, want source/address_not_allowed", err)
	}
	if len(secret.paths) != 0 {
		t.Fatalf("redirect reached private target: %v", secret.paths)
	}
}

func TestPooledTransportHonorsPerRequestContextTimeouts(t *testing.T) {
	doc := testdata(t, "rss2.xml")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, doc)
	}))
	defer srv.Close()

	f := newFeed()
	t.Cleanup(func() {
		f.transport(true).CloseIdleConnections()
	})

	// Per-request context deadline shorter than defaultTimeout cancels promptly.
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err := f.Fetch(ctx, request(t, allowPrivate, cfg(srv.URL+"/slow"), "", nil, testNow))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("per-request ctx timeout: got %v, want context.DeadlineExceeded", err)
	}

	// The pooled transport remains healthy for subsequent requests.
	page, err := f.Fetch(context.Background(), request(t, allowPrivate, cfg(srv.URL+"/fast"), "", nil, testNow))
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("subsequent fetch after ctx timeout: %v %+v", err, page)
	}
}

// collapseReference is the pre-optimization implementation of collapse, kept in
// tests to assert byte-for-byte equivalence across edge cases and random inputs.
func collapseReference(s string) string {
	lines := strings.Split(s, "\n")
	out := lines[:0]
	for _, line := range lines {
		line = strings.Join(strings.FieldsFunc(line, func(r rune) bool { return unicode.IsSpace(r) || r == 0 || r == unicode.ReplacementChar }), " ")
		if line != "" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func TestCollapseMatchesReference(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"single_word", "hello"},
		{"single_unicode_word", "日本語テスト"},
		{"only_spaces", "   \t\r\v\f   "},
		{"only_newlines", "\n\n\n"},
		{"only_nul_and_fffd", "\x00\ufffd\x00\n\ufffd\x00"},
		{"only_invalid_utf8", "\x80\xff\xc3\xe2\x82\n\xf0\x90\x80"},
		{"leading_trailing_spaces", "  \t hello   world \t  "},
		{"blank_lines_and_crlf", "\r\n\n  first \r\n \t \n\n  second   line \r\n\n"},
		{"nul_inside_word", "foo\x00bar\x00\x00baz"},
		{"fffd_inside_word", "foo\ufffdbar\ufffd\ufffdbaz"},
		{"invalid_utf8_inside_word", "foo\xffbar\x80\xc3baz\xe2\x82qux"},
		{"unicode_spaces_all", "a\u0085b\u00a0c\u1680d\u2000e\u2001f\u2002g\u2003h\u2004i\u2005j\u2006k\u2007l\u2008m\u2009n\u200ao\u2028p\u2029q\u202fr\u205fs\u3000t"},
		{"non_space_invisible_preserved", "a\u200bb\ufeffc\x01d\x07e\x1ff\x7fg"},
		{"mixed_unicode_and_blank_lines", "\u3000\n\u00a0  café\u2028naïve \x00 \ufffd \n\u2029\u0085\n\t日本語\u3000テスト\n\n"},
		{"emoji_and_zwj", "  👩‍👩‍👧‍👦 \u00a0 🚀\x00✨ \n\n 🌍  "},
		{"single_byte_non_ascii_valid", "é"},
		{"leading_non_ascii_word_then_space", "é   à"},
		{"trailing_newline_after_clean_word", "clean\n"},
		{"leading_newline_before_clean_word", "\nclean"},
		{"invalid_utf8_at_start_and_end", "\xffhello\xfe"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := collapse(tc.in)
			want := collapseReference(tc.in)
			if got != want {
				t.Fatalf("collapse(%q) = %q, want %q", tc.in, got, want)
			}
		})
	}

	// Exhaustive check of every ASCII byte 0x00..0x7F individually and between words.
	for b := 0; b < 0x80; b++ {
		for _, in := range []string{
			string([]byte{byte(b)}),
			"a" + string([]byte{byte(b)}) + "b",
			string([]byte{byte(b)}) + "x" + string([]byte{byte(b)}),
		} {
			if got, want := collapse(in), collapseReference(in); got != want {
				t.Fatalf("byte 0x%02x input %q: got %q, want %q", b, in, got, want)
			}
		}
	}

	// Deterministic randomized corpus mixing ASCII, NUL, U+FFFD, invalid UTF-8,
	// Unicode spaces, blank lines, and multi-byte text.
	tokens := []string{
		"a", "word", "café", "日", "🚀",
		" ", "\t", "\r", "\v", "\f", "\n", "\r\n", "\n\n",
		"\x00", "\ufffd", "\x80", "\xff", "\xc3", "\xe2\x82",
		"\u0085", "\u00a0", "\u1680", "\u2000", "\u200a", "\u2028", "\u2029", "\u202f", "\u205f", "\u3000",
		"\u200b", "\ufeff", "\x01",
	}
	rng := rand.New(rand.NewSource(34194))
	for i := 0; i < 5000; i++ {
		var sb strings.Builder
		n := rng.Intn(24)
		for j := 0; j < n; j++ {
			sb.WriteString(tokens[rng.Intn(len(tokens))])
		}
		in := sb.String()
		if got, want := collapse(in), collapseReference(in); got != want {
			t.Fatalf("case %d input %q: got %q, want %q", i, in, got, want)
		}
	}
}

func TestEncodeCheckpointTrim(t *testing.T) {
	t.Run("under_limit_matches_encode", func(t *testing.T) {
		cpIn := checkpoint{
			ETag:         `"v1"`,
			LastModified: "Tue, 01 Sep 2026 10:00:00 GMT",
			TTLSeconds:   900,
			Seen: []seen{
				{Key: "32c3b9364cde3e16", Revision: "f6e8686356403ff3"},
				{Key: "6c9b19cb967b563d", Revision: "ebabe9539175d4cd"},
			},
		}
		got := encodeCheckpoint(cpIn, maxCheckpointBytes)
		want := encode(cpIn)
		if string(got) != string(want) {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("over_limit_hex_keeps_maximal_newest_suffix", func(t *testing.T) {
		entries := make([]seen, seenCap)
		for i := range entries {
			entries[i] = seen{Key: fmt.Sprintf("%064x", i), Revision: fmt.Sprintf("%016x", i)}
		}
		cpIn := checkpoint{ETag: `"v2"`, Seen: entries}
		raw := encodeCheckpoint(cpIn, maxCheckpointBytes)
		if len(raw) > maxCheckpointBytes {
			t.Fatalf("checkpoint %d bytes > max %d", len(raw), maxCheckpointBytes)
		}
		var out checkpoint
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Seen) == 0 {
			t.Fatal("expected non-empty Seen suffix")
		}
		// Must be an exact suffix of entries (newest preserved).
		offset := len(entries) - len(out.Seen)
		for i, s := range out.Seen {
			if s != entries[offset+i] {
				t.Fatalf("entry %d = %+v, want %+v", i, s, entries[offset+i])
			}
		}
		// Keeping one more older entry would exceed maxCheckpointBytes.
		if offset > 0 {
			oneMore := checkpoint{ETag: cpIn.ETag, Seen: entries[offset-1:]}
			if len(encode(oneMore)) <= maxCheckpointBytes {
				t.Fatalf("over-trimmed: keeping one more entry only takes %d <= %d bytes", len(encode(oneMore)), maxCheckpointBytes)
			}
		}
	})

	t.Run("over_limit_with_escaped_json_characters", func(t *testing.T) {
		entries := make([]seen, 400)
		for i := range entries {
			entries[i] = seen{
				Key:      fmt.Sprintf(`"key\<%d>&%s"`, i, strings.Repeat("a", 40)),
				Revision: fmt.Sprintf("rev\x00%016x", i),
			}
		}
		cpIn := checkpoint{ETag: `"esc"`, Seen: entries}
		limit := 8 << 10
		raw := encodeCheckpoint(cpIn, limit)
		if len(raw) > limit {
			t.Fatalf("escaped checkpoint %d bytes > limit %d", len(raw), limit)
		}
		var out checkpoint
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Seen) == 0 {
			t.Fatal("expected non-empty suffix for escaped entries")
		}
		offset := len(entries) - len(out.Seen)
		for i, s := range out.Seen {
			if s != entries[offset+i] {
				t.Fatalf("escaped entry %d = %+v, want %+v", i, s, entries[offset+i])
			}
		}
		if offset > 0 {
			oneMore := checkpoint{ETag: cpIn.ETag, Seen: entries[offset-1:]}
			if len(encode(oneMore)) <= limit {
				t.Fatalf("escaped over-trimmed: keeping one more entry only takes %d <= %d bytes", len(encode(oneMore)), limit)
			}
		}
	})

	t.Run("jsonStringLen_matches_json_marshal", func(t *testing.T) {
		for b := 0; b < 256; b++ {
			s := string([]byte{byte(b)})
			raw, _ := json.Marshal(s)
			if got, want := jsonStringLen(s)+2, len(raw); got != want {
				t.Fatalf("byte 0x%02x: jsonStringLen+2=%d, len(json.Marshal)=%d (%s)", b, got, want, raw)
			}
		}
		for _, s := range []string{"", "plain-hex-0123456789abcdef", "a\u2028b\u2029c", "日本語🚀", "\ufffd", "\xc3\x28\xe2\x82\xed\xa0\x80", `"<>&\` + "\x00\x08\x0c\n\r\t\xff"} {
			raw, _ := json.Marshal(s)
			if got, want := jsonStringLen(s)+2, len(raw); got != want {
				t.Fatalf("string %q: jsonStringLen+2=%d, len(json.Marshal)=%d (%s)", s, got, want, raw)
			}
		}
	})

	t.Run("extreme_limit_drops_all_seen", func(t *testing.T) {
		cpIn := checkpoint{
			ETag: `"tiny"`,
			Seen: []seen{
				{Key: strings.Repeat("a", 64), Revision: strings.Repeat("b", 16)},
				{Key: strings.Repeat("c", 64), Revision: strings.Repeat("d", 16)},
			},
		}
		raw := encodeCheckpoint(cpIn, 32)
		var out checkpoint
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Seen) != 0 || out.ETag != `"tiny"` {
			t.Fatalf("got %+v, want empty Seen with ETag preserved", out)
		}
		if strings.Contains(string(raw), `"seen"`) {
			t.Fatalf("empty seen should be omitted: %s", raw)
		}
	})
}

func benchmarkRequest(b *testing.B, config string, cpIn json.RawMessage) *quivrplugin.FetchRequest {
	b.Helper()
	if cpIn == nil {
		cpIn = json.RawMessage("null")
	}
	body := fmt.Sprintf(`{"invocation_id":"inv","contribution":"connector","organization_id":"org","configuration":%s,"connector":{"instance_id":"c","kind":"rss","config":%s},"credential":null,"checkpoint":%s,"now":%q,"page_in_run":0,"reads_today":0}`,
		allowPrivate, config, cpIn, testNow.Format(time.RFC3339))
	var req quivrplugin.FetchRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		b.Fatal(err)
	}
	return &req
}

func BenchmarkFetchKeepAlive(b *testing.B) {
	rss2, err := os.ReadFile("../testdata/rss2.xml")
	if err != nil {
		b.Fatal(err)
	}

	b.Run("304_not_modified", func(b *testing.B) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write(rss2)
		}))
		defer srv.Close()

		f := &feed{}
		initialCP, _ := json.Marshal(checkpoint{ETag: `"v1"`})
		req := benchmarkRequest(b, cfg(srv.URL, `,"honor_ttl":false`), initialCP)
		ctx := context.Background()

		// Warm up one call so keep-alive pooling is measured in steady state.
		if _, err := f.Fetch(ctx, req); err != nil {
			b.Fatal(err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := f.Fetch(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("200_rss2", func(b *testing.B) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write(rss2)
		}))
		defer srv.Close()

		f := &feed{}
		req := benchmarkRequest(b, cfg(srv.URL, `,"honor_ttl":false`), nil)
		ctx := context.Background()

		if _, err := f.Fetch(ctx, req); err != nil {
			b.Fatal(err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := f.Fetch(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("200_large_feed_2mb", func(b *testing.B) {
		var sb strings.Builder
		sb.WriteString(`<rss version="2.0"><channel><title>Large Feed</title><link>https://example.org/</link>`)
		para := "<p>  Lorem   ipsum\t\tdolor\u00a0sit amet,\n\n\n  consectetur   adipiscing   elit.  </p>"
		bodyHTML := strings.Repeat(para, 120) // ~9 KiB per item
		for i := 0; i < 200; i++ {
			fmt.Fprintf(&sb, `<item><guid>item-%d</guid><title>Story %d</title><description><![CDATA[%s]]></description></item>`, i, i, bodyHTML)
		}
		sb.WriteString(`</channel></rss>`)
		largeDoc := []byte(sb.String())

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write(largeDoc)
		}))
		defer srv.Close()

		f := &feed{}
		// Warm up and capture settled checkpoint so Fetch measures download + parse + map + checkpoint.
		req0 := benchmarkRequest(b, cfg(srv.URL, `,"honor_ttl":false`), nil)
		ctx := context.Background()
		p, err := f.Fetch(ctx, req0)
		if err != nil {
			b.Fatal(err)
		}
		settledCP := cp(p)
		req := benchmarkRequest(b, cfg(srv.URL, `,"honor_ttl":false`), settledCP)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := f.Fetch(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkFetchOversizedCheckpointTrim(b *testing.B) {
	rss2, err := os.ReadFile("../testdata/rss2.xml")
	if err != nil {
		b.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write(rss2)
	}))
	defer srv.Close()

	old := make([]seen, seenCap)
	for i := range old {
		old[i] = seen{Key: fmt.Sprintf("%064x", i), Revision: fmt.Sprintf("%016x", i)}
	}
	startCP, _ := json.Marshal(checkpoint{Seen: old})

	f := &feed{}
	req := benchmarkRequest(b, cfg(srv.URL, `,"honor_ttl":false`), startCP)
	ctx := context.Background()

	if _, err := f.Fetch(ctx, req); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p, err := f.Fetch(ctx, req)
		if err != nil {
			b.Fatal(err)
		}
		if len(cp(p)) > maxCheckpointBytes {
			b.Fatalf("checkpoint exceeded max: %d", len(cp(p)))
		}
	}
}

func BenchmarkCollapse(b *testing.B) {
	cases := []struct {
		name string
		in   string
	}{
		{
			name: "small_mixed",
			in:   "  \n\n  Hello\t\t  world\u00a0!\n   \n\tSecond\x00line\ufffdhere  \n\n",
		},
		{
			name: "large_article_100kb",
			in:   strings.Repeat("   Lorem   ipsum\tdolor\u00a0sit amet, consectetur adipiscing elit.\n\n   \t \n  Sed do eiusmod tempor\x00incididunt ut labore.\r\n\n", 900),
		},
		{
			name: "unicode_heavy",
			in:   strings.Repeat("  日本語\u3000テスト\u2028café\u00a0naïve\ufffd\x00résumé  \n\n  ", 500),
		},
		{
			name: "single_clean_word",
			in:   "https://news.example.org/articles/2026/09/headline",
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.in)))
			for i := 0; i < b.N; i++ {
				_ = collapse(tc.in)
			}
		})
	}
}
