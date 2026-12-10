package quivrplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"strings"
	"testing"
	"time"
)

// singlePassReplacer is the rejected alternative to Redact's ReplaceAll loop:
// one strings.Replacer compiled from the longest-first secrets. Tests hold
// Redact to its output; benchmarks show its build cost outweighs the gain.
func singlePassReplacer(secrets []string) *strings.Replacer {
	oldnew := make([]string, 0, 2*len(secrets))
	for _, s := range secrets {
		oldnew = append(oldnew, s, Redacted)
	}
	return strings.NewReplacer(oldnew...)
}

func credentialFor(t testing.TB, values ...string) Credential {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"values": values})
	if err != nil {
		t.Fatal(err)
	}
	return newCredential(raw)
}

func TestRedactSinglePassKeepsLongestFirstScrubbing(t *testing.T) {
	cases := []struct {
		name    string
		secrets []string
		in      string
		want    string
	}{
		{"secret contains a shorter secret", []string{"secret", "secret123"}, "a secret123 b secret c", "a [redacted] b [redacted] c"},
		{"shorter secret in the middle", []string{"tok-inner-tok", "inner"}, "x tok-inner-tok inner", "x [redacted] [redacted]"},
		{"shorter secret as suffix", []string{"abcdefgh", "efgh"}, "abcdefghefgh", "[redacted][redacted]"},
		{"adjacent and repeated", []string{"k3y-alpha", "k3y-beta"}, "k3y-alphak3y-betak3y-alpha", "[redacted][redacted][redacted]"},
		{"escaped JSON form", []string{`pa"ss\word`}, `{"p":"pa\"ss\\word"} raw pa"ss\word`, `{"p":"[redacted]"} raw [redacted]`},
		{"HTML-escaped JSON form", []string{"<tok&en>"}, "\"\\u003ctok\\u0026en\\u003e\" and <tok&en>", `"[redacted]" and [redacted]`},
		{"no secret present", []string{"secret123"}, "nothing to see", "nothing to see"},
		{"empty input", []string{"secret123"}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := credentialFor(t, tc.secrets...)
			got := c.Redact(tc.in)
			if got != tc.want {
				t.Fatalf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if single := singlePassReplacer(c.secrets).Replace(tc.in); got != single {
				t.Fatalf("Redact(%q) = %q, single-pass replacer = %q", tc.in, got, single)
			}
			for _, s := range c.secrets {
				if strings.Contains(got, s) {
					t.Fatalf("secret %q leaked in %q", s, got)
				}
			}
		})
	}
}

// TestRedactNeverLeaksAWholeSecret builds random overlapping secrets and
// messages from an alphabet disjoint from [redacted], so any secret left in
// the output came from the input rather than from the marker.
func TestRedactNeverLeaksAWholeSecret(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	const alphabet = "xyz01"
	word := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	for iter := 0; iter < 3000; iter++ {
		var values []string
		for n := 1 + rng.Intn(5); n > 0; n-- {
			switch {
			case len(values) > 0 && rng.Intn(3) == 0:
				// Derive from an existing secret so values nest and overlap.
				base := values[rng.Intn(len(values))]
				values = append(values, base+word(rng.Intn(4)), word(rng.Intn(3))+base[:len(base)/2+2])
			default:
				values = append(values, word(minSecretLength+rng.Intn(5)))
			}
		}
		c := credentialFor(t, values...)
		var msg strings.Builder
		for n := rng.Intn(8); n > 0; n-- {
			if rng.Intn(2) == 0 {
				msg.WriteString(c.secrets[rng.Intn(len(c.secrets))])
			} else {
				msg.WriteString(word(rng.Intn(6)))
			}
		}
		in := msg.String()
		got, single := c.Redact(in), singlePassReplacer(c.secrets).Replace(in)
		for _, s := range c.secrets {
			if strings.Contains(got, s) {
				t.Fatalf("secrets %q: Redact(%q) = %q leaks %q", c.secrets, in, got, s)
			}
			if strings.Contains(single, s) {
				t.Fatalf("secrets %q: single-pass(%q) = %q leaks %q", c.secrets, in, single, s)
			}
		}
	}
}

func TestOverlappingSecretsNeverPrint(t *testing.T) {
	c := newCredential(json.RawMessage(`{"long":"secret123","short":"secret","html":"<s&cret>"}`))
	type holder struct{ Credential Credential }
	var jsonLogs, textLogs bytes.Buffer
	for _, next := range []slog.Handler{slog.NewJSONHandler(&jsonLogs, nil), slog.NewTextHandler(&textLogs, nil)} {
		logger := slog.New(redactingHandler{next: next, credential: c}).With("bound", "secret123", "c", c).WithGroup("g")
		logger.Info("login secret123 then secret and <s&cret>",
			"credential", c, "token", "secret", "any", []string{"xsecret123y"},
			"group", slog.GroupValue(slog.String("inner", "secretsecret123")),
			"err", fmt.Errorf("bad key %s", "secret123"))
	}
	text, _ := c.MarshalText()
	encoded, _ := json.Marshal(holder{c})
	direct, _ := c.MarshalJSON()
	outputs := []string{
		c.String(), c.GoString(), c.LogValue().String(), string(text), string(direct), string(encoded),
		fmt.Sprintf("%v|%+v|%#v|%s|%q|%x|%d|%10s", c, c, c, c, c, c, c, c),
		fmt.Sprintf("%v|%+v|%#v", holder{c}, holder{c}, &holder{c}),
		c.Redact("header secret123 secret <s&cret> \\u003cs\\u0026cret\\u003e"),
		jsonLogs.String(), textLogs.String(),
	}
	for _, out := range outputs {
		if strings.Contains(out, "secret") || strings.Contains(out, "s&cret") || strings.Contains(out, "s\\u0026cret") {
			t.Fatalf("credential printed: %s", out)
		}
		if !strings.Contains(out, Redacted) {
			t.Fatalf("missing %s marker: %s", Redacted, out)
		}
	}
}

func TestNeedsJSONEscapeMatchesJSONMarshal(t *testing.T) {
	check := func(s string) {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if want := string(b) != `"`+s+`"`; needsJSONEscape(s) != want {
			t.Fatalf("needsJSONEscape(%q) = %v, json.Marshal gives %s", s, !want, b)
		}
	}
	// Every rune up to U+3000 (ASCII, Latin, U+2028/U+2029), then a stride
	// through the rest including surrogates and the top of the range.
	for r := rune(0); r <= 0x10FFFF; r++ {
		if r > 0x3000 && r%97 != 0 && (r < 0xD7F0 || r > 0xE010) && r < 0x10FFF0 {
			continue
		}
		check("ab" + string(r) + "cd")
	}
	for b := 0; b < 256; b++ {
		check(string([]byte{byte(b)}))
		check("abc" + string([]byte{byte(b)}))
	}
	for _, s := range []string{"\xe2\x80", "\xe2\x80\xa8", "x\xe2\x80\xa9", "\xed\xa0\x80", "\xf4\x90\x80\x80", "plain-token"} {
		check(s)
	}
}

func TestCollectSecretsAddsEscapedFormOnlyWhenNeeded(t *testing.T) {
	set := map[string]bool{}
	collectSecrets(map[string]any{"a": "plain-token", "b": `q"uo<te`, "c": "tiny", "d": "no", "e": []any{"line\nbreak"}}, set)
	want := map[string]bool{"plain-token": true, `q"uo<te`: true, "q\\\"uo\\u003cte": true, "tiny": true, "line\nbreak": true, `line\nbreak`: true}
	if len(set) != len(want) {
		t.Fatalf("collected %v, want %v", set, want)
	}
	for s := range want {
		if !set[s] {
			t.Fatalf("collected %v, missing %q", set, s)
		}
	}
}

// countingHandler records what reaches it without allocating.
type countingHandler struct {
	records int
	last    slog.Record
}

func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *countingHandler) Handle(_ context.Context, r slog.Record) error {
	h.records++
	h.last = r
	return nil
}
func (h *countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countingHandler) WithGroup(string) slog.Handler      { return h }

func TestKeylessCredentialSkipsScrubbing(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, {}, json.RawMessage("null")} {
		c := newCredential(raw)
		if !c.IsNull() || c.secrets != nil {
			t.Fatalf("newCredential(%q) = %#v secrets=%q", raw, c.IsNull(), c.secrets)
		}
		if err := c.Decode(&struct{}{}); err == nil {
			t.Fatalf("Decode(%q) succeeded", raw)
		}
		if got := c.Redact("unchanged text"); got != "unchanged text" {
			t.Fatalf("Redact = %q", got)
		}
		next := &countingHandler{}
		h := redactingHandler{next: next, credential: c}
		if h.WithAttrs([]slog.Attr{slog.String("k", "v")}) != slog.Handler(next) || h.WithGroup("g") != slog.Handler(next) {
			t.Fatal("keyless handler did not delegate WithAttrs/WithGroup to the wrapped handler")
		}
		r := slog.NewRecord(time.Unix(1, 0), slog.LevelInfo, "msg", 0)
		r.AddAttrs(slog.Any("payload", []int{1, 2}))
		ctx := context.Background()
		if allocs := testing.AllocsPerRun(100, func() { _ = h.Handle(ctx, r) }); allocs != 0 {
			t.Fatalf("keyless Handle allocated %v times per record", allocs)
		}
		var kind slog.Kind
		next.last.Attrs(func(a slog.Attr) bool { kind = a.Value.Kind(); return true })
		if next.last.Message != "msg" || kind != slog.KindAny {
			t.Fatalf("keyless Handle rewrote the record: %q %v", next.last.Message, kind)
		}
	}
}

// TestHandBuiltCredentialStillScrubs guards the health redactor, which builds
// Credential{secrets: ...} directly instead of through newCredential.
func TestHandBuiltCredentialStillScrubs(t *testing.T) {
	c := Credential{secrets: []string{"health-ring-secret", "short"}}
	if got := c.Redact("x health-ring-secret short"); got != "x [redacted] [redacted]" {
		t.Fatalf("Redact = %q", got)
	}
	var logs bytes.Buffer
	slog.New(redactingHandler{next: slog.NewJSONHandler(&logs, nil), credential: c}).
		With("bound", "short").Error("boom health-ring-secret", "panic", "short")
	if strings.Contains(logs.String(), "health-ring-secret") || strings.Contains(logs.String(), "short") {
		t.Fatalf("hand-built credential leaked: %s", logs.String())
	}
}

var benchSecrets = []string{"sk-live-0123456789abcdef", "0123456789abcdef", "refresh-token-xyz", "client-secret-42", "user@example.com", "p4ssw0rd!"}

const benchMessage = "upstream rejected request: Authorization: Bearer sk-live-0123456789abcdef; refresh=refresh-token-xyz; " +
	"account user@example.com retried 3 times against https://api.example.com/v1/items?page=2 with status 401"

func benchCredential(b *testing.B) Credential {
	c := credentialFor(b, benchSecrets...)
	b.ResetTimer()
	return c
}

const benchCleanMessage = "upstream rejected request: status 401 after 3 retries against https://api.example.com/v1/items?page=2 for account 42"

func TestRedactWithoutAMatchDoesNotAllocate(t *testing.T) {
	c := credentialFor(t, benchSecrets...)
	for _, s := range []string{benchCleanMessage, "3", ""} {
		if allocs := testing.AllocsPerRun(100, func() { _ = c.Redact(s) }); allocs != 0 {
			t.Fatalf("Redact(%q) allocated %v times", s, allocs)
		}
	}
}

func BenchmarkCredentialRedact(b *testing.B) {
	for _, msg := range []struct{ name, s string }{{"clean", benchCleanMessage}, {"dirty", benchMessage}} {
		b.Run(msg.name+"/replaceall", func(b *testing.B) {
			c := benchCredential(b)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = c.Redact(msg.s)
			}
		})
		b.Run(msg.name+"/replacer-prebuilt", func(b *testing.B) {
			r := singlePassReplacer(credentialFor(b, benchSecrets...).secrets)
			r.Replace("") // strings.Replacer builds lazily; keep the build out of the loop.
			b.ResetTimer()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = r.Replace(msg.s)
			}
		})
	}
}

func BenchmarkNewCredential(b *testing.B) {
	object, _ := json.Marshal(map[string]any{"token": benchSecrets[0], "refresh": benchSecrets[2], "client": map[string]any{"id": "client-id-1", "secret": benchSecrets[3]}})
	for _, bc := range []struct {
		name string
		raw  json.RawMessage
	}{{"null", json.RawMessage("null")}, {"object", object}} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = newCredential(bc.raw)
			}
		})
	}
	// One invocation that scrubs once: what a compiled replacer would add.
	b.Run("object+redact/replaceall", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = newCredential(object).Redact(benchMessage)
		}
	})
	b.Run("object+redact/replacer", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = singlePassReplacer(newCredential(object).secrets).Replace(benchMessage)
		}
	})
}

func BenchmarkRedactingHandler(b *testing.B) {
	for _, bc := range []struct {
		name string
		c    Credential
	}{{"keyless", newCredential(json.RawMessage("null"))}, {"keyed", credentialFor(b, benchSecrets...)}} {
		b.Run(bc.name, func(b *testing.B) {
			logger := slog.New(redactingHandler{next: slog.NewJSONHandler(io.Discard, nil), credential: bc.c}).
				With("invocation_id", "inv-1", "trace_id", "0af7651916cd43dd8448eb211c80319c")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				logger.Info(benchMessage, "status", 401, "attempt", "3")
			}
		})
	}
}
