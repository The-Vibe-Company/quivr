package quivrplugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"unicode/utf8"
)

// Redacted is what a Credential prints as.
const Redacted = "[redacted]"

// minSecretLength is the shortest credential string the SDK scrubs from
// messages: shorter values ("true", "en") would mangle ordinary text.
const minSecretLength = 4

// Credential is the decrypted Deposited Credential the core sends for one
// invocation. It never prints: fmt verbs, JSON encoding and slog all show
// [redacted]. Decode it into your own struct to use it, and do not log that
// struct.
type Credential struct {
	raw     json.RawMessage
	secrets []string
}

func newCredential(raw json.RawMessage) Credential {
	c := Credential{raw: raw}
	if c.IsNull() {
		// Keyless kinds: nothing to scrub, so skip the JSON decode entirely.
		return c
	}
	var v any
	if json.Unmarshal(raw, &v) == nil {
		set := map[string]bool{}
		collectSecrets(v, set)
		for s := range set {
			c.secrets = append(c.secrets, s)
		}
		// Longest first, so a secret containing another is scrubbed whole.
		// Ties break lexically so the order never depends on map iteration.
		sort.Slice(c.secrets, func(i, j int) bool {
			a, b := c.secrets[i], c.secrets[j]
			if len(a) != len(b) {
				return len(a) > len(b)
			}
			return a < b
		})
	}
	return c
}

// IsNull reports whether the kind takes no credential (the core sent null).
func (c Credential) IsNull() bool {
	return len(c.raw) == 0 || string(c.raw) == "null"
}

// Decode unmarshals the credential JSON object into v.
func (c Credential) Decode(v any) error {
	if c.IsNull() {
		return fmt.Errorf("no credential")
	}
	return json.Unmarshal(c.raw, v)
}

// Redact replaces every credential value in s with [redacted].
func (c Credential) Redact(s string) string {
	// One ReplaceAll per secret rather than a compiled strings.Replacer: the
	// Replacer's build costs more than a credential's few scrubs ever save.
	// See BenchmarkNewCredential in redact_perf_test.go.
	for _, secret := range c.secrets {
		s = strings.ReplaceAll(s, secret, Redacted)
	}
	return s
}

func (c Credential) String() string                  { return Redacted }
func (c Credential) GoString() string                { return Redacted }
func (c Credential) Format(f fmt.State, _ rune)      { _, _ = f.Write([]byte(Redacted)) }
func (c Credential) MarshalJSON() ([]byte, error)    { return json.Marshal(Redacted) }
func (c Credential) LogValue() slog.Value            { return slog.StringValue(Redacted) }
func (c Credential) MarshalText() ([]byte, error)    { return []byte(Redacted), nil }
func (c *Credential) UnmarshalJSON(raw []byte) error { *c = newCredential(raw); return nil }

func collectSecrets(v any, into map[string]bool) {
	switch v := v.(type) {
	case string:
		if len(v) >= minSecretLength {
			into[v] = true
			if !needsJSONEscape(v) {
				// json.Marshal would only add the quotes: v is its own JSON form.
				return
			}
			if b, err := json.Marshal(v); err == nil {
				// The value as it appears inside JSON text.
				if escaped := strings.Trim(string(b), `"`); escaped != v {
					into[escaped] = true
				}
			}
		}
	case map[string]any:
		for _, e := range v {
			collectSecrets(e, into)
		}
	case []any:
		for _, e := range v {
			collectSecrets(e, into)
		}
	}
}

// needsJSONEscape reports whether json.Marshal writes s other than verbatim
// between quotes: control bytes, '"', '\\', the HTML-escaped '<', '>' and '&',
// U+2028 and U+2029, and invalid UTF-8 (rewritten as U+FFFD).
func needsJSONEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		switch b := s[i]; {
		case b < 0x20, b == '"', b == '\\', b == '<', b == '>', b == '&':
			return true
		case b == 0xE2 && i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xA8 || s[i+2] == 0xA9):
			return true
		}
	}
	return !utf8.ValidString(s)
}

// redactingHandler scrubs the credential's values from a record's message
// and attributes before the wrapped handler sees them.
type redactingHandler struct {
	next       slog.Handler
	credential Credential
}

func (h redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

// scrubs reports whether the credential holds any value to remove. When it
// holds none (keyless kinds), records pass straight to the wrapped handler.
func (h redactingHandler) scrubs() bool { return len(h.credential.secrets) > 0 }

func (h redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	if !h.scrubs() {
		return h.next.Handle(ctx, r)
	}
	out := slog.NewRecord(r.Time, r.Level, h.credential.Redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.attr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h redactingHandler) attr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, h.credential.Redact(v.String()))
	case slog.KindGroup:
		attrs := v.Group()
		out := make([]any, len(attrs))
		for i, g := range attrs {
			out[i] = h.attr(g)
		}
		return slog.Group(a.Key, out...)
	case slog.KindAny:
		return slog.String(a.Key, h.credential.Redact(fmt.Sprint(v.Any())))
	}
	return slog.Attr{Key: a.Key, Value: v}
}

func (h redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if !h.scrubs() {
		return h.next.WithAttrs(attrs)
	}
	scrubbed := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		scrubbed[i] = h.attr(a)
	}
	return redactingHandler{next: h.next.WithAttrs(scrubbed), credential: h.credential}
}

func (h redactingHandler) WithGroup(name string) slog.Handler {
	if !h.scrubs() {
		return h.next.WithGroup(name)
	}
	return redactingHandler{next: h.next.WithGroup(name), credential: h.credential}
}
