package pagetoken_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/transport/pagetoken"
)

// This is the owner of signed page-token integrity, route isolation and expiry.
// Route tests own filter binding and the public status/code of a refusal.
func TestSignedPageToken(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	type position struct {
		After string `json:"after"`
		Scope string `json:"scope"`
	}
	token, err := pagetoken.Encode(key, "records", position{"record_7", "scope_2"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	expiring, err := pagetoken.Encode(key, "records", position{"record_7", "scope_2"}, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	tampered := "eyJhZnRlciI6InJlY29yZF84Iiwic2NvcGUiOiJzY29wZV8yIn0." + parts[1]
	for _, tc := range []struct {
		name, token, domain string
		key                 []byte
		at                  time.Time
		want                error
	}{
		{"round trip", token, "records", key, now, nil},
		{"no expiry", token, "records", key, now.AddDate(20, 0, 0), nil},
		{"before expiry", expiring, "records", key, now.Add(59 * time.Second), nil},
		{"at expiry", expiring, "records", key, now.Add(time.Minute), pagetoken.ErrExpired},
		{"after expiry", expiring, "records", key, now.Add(2 * time.Minute), pagetoken.ErrExpired},
		{"tampered payload", tampered, "records", key, now, pagetoken.ErrInvalid},
		{"tampered signature", parts[0] + ".AA", "records", key, now, pagetoken.ErrInvalid},
		{"wrong route", token, "corpora", key, now, pagetoken.ErrInvalid},
		{"wrong key", token, "records", []byte("different secret"), now, pagetoken.ErrInvalid},
		{"missing signature", parts[0], "records", key, now, pagetoken.ErrInvalid},
		{"invalid base64", "%!.%", "records", key, now, pagetoken.ErrInvalid},
		{"extra component", token + ".extra", "records", key, now, pagetoken.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got position
			err := pagetoken.Decode(tc.key, tc.domain, tc.token, &got, tc.at)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Decode = %v; want %v", err, tc.want)
			}
			if err == nil && (got.After != "record_7" || got.Scope != "scope_2") {
				t.Fatalf("position = %+v; want record_7 in scope_2", got)
			}
		})
	}
}

func TestSealedPageToken(t *testing.T) {
	type position struct{ After string }
	key := []byte("0123456789abcdef0123456789abcdef")
	want := position{After: "record_7"}
	token, err := pagetoken.Seal(key, "records", want)
	if err != nil {
		t.Fatal(err)
	}
	var got position
	if err = pagetoken.Open(key, "records", token, &got); err != nil || got != want {
		t.Fatalf("Open returned %+v, %v; want %+v", got, err, want)
	}
	for _, tc := range []struct {
		name, token, domain string
		key                 []byte
	}{
		{"wrong route", token, "corpora", key},
		{"wrong key", token, "records", []byte("another key")},
		{"missing prefix", strings.TrimPrefix(token, "sealed."), "records", key},
		{"invalid encoding", "sealed.%", "records", key},
		{"short ciphertext", "sealed.YQ", "records", key},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := pagetoken.Open(tc.key, tc.domain, tc.token, &position{}); !errors.Is(err, pagetoken.ErrInvalid) {
				t.Fatalf("Open returned %v; want invalid token", err)
			}
		})
	}
}

func signRawForTest(key []byte, domain string, raw []byte) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(domain + "\x00"))
	h.Write(raw)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func TestSignedPageTokenEdgeCases(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	type position struct {
		After string `json:"after"`
		Scope string `json:"scope"`
	}

	t.Run("encode with expiry rejects non-object payloads", func(t *testing.T) {
		for _, payload := range []any{nil, []int{1, 2}, "str", 42, (map[string]any)(nil)} {
			if _, err := pagetoken.Encode(key, "records", payload, now.Add(time.Minute)); !errors.Is(err, pagetoken.ErrInvalid) {
				t.Fatalf("Encode(%T) = %v; want ErrInvalid", payload, err)
			}
		}
	})

	t.Run("encode with expiry on empty struct", func(t *testing.T) {
		tok, err := pagetoken.Encode(key, "records", struct{}{}, now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		var got struct{}
		if err := pagetoken.Decode(key, "records", tok, &got, now); err != nil {
			t.Fatalf("Decode before expiry = %v; want nil", err)
		}
		if err := pagetoken.Decode(key, "records", tok, &got, now.Add(time.Minute)); !errors.Is(err, pagetoken.ErrExpired) {
			t.Fatalf("Decode at expiry = %v; want ErrExpired", err)
		}
	})

	t.Run("encode with expiry overwrites existing exp key", func(t *testing.T) {
		payload := map[string]any{"after": "record_7", "exp": int64(1)}
		tok, err := pagetoken.Encode(key, "records", payload, now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		var got position
		if err := pagetoken.Decode(key, "records", tok, &got, now); err != nil {
			t.Fatalf("Decode before new expiry = %v; want nil", err)
		}
		if got.After != "record_7" {
			t.Fatalf("got.After = %q; want record_7", got.After)
		}
		if err := pagetoken.Decode(key, "records", tok, &got, now.Add(time.Minute)); !errors.Is(err, pagetoken.ErrExpired) {
			t.Fatalf("Decode at new expiry = %v; want ErrExpired", err)
		}
	})

	t.Run("encode with expiry when value contains literal exp", func(t *testing.T) {
		tok, err := pagetoken.Encode(key, "records", position{After: `item "exp" 1`, Scope: "s"}, now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		var got position
		if err := pagetoken.Decode(key, "records", tok, &got, now); err != nil {
			t.Fatalf("Decode before expiry = %v; want nil", err)
		}
		if got.After != `item "exp" 1` || got.Scope != "s" {
			t.Fatalf("got = %+v; want item \"exp\" 1 in s", got)
		}
		if err := pagetoken.Decode(key, "records", tok, &got, now.Add(time.Minute)); !errors.Is(err, pagetoken.ErrExpired) {
			t.Fatalf("Decode at expiry = %v; want ErrExpired", err)
		}
	})

	t.Run("long domain exceeds inline sign buffer", func(t *testing.T) {
		longDomain := strings.Repeat("route-segment/", 8)
		tok, err := pagetoken.Encode(key, longDomain, position{After: "record_7", Scope: "scope_2"}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		var got position
		if err := pagetoken.Decode(key, longDomain, tok, &got, now); err != nil {
			t.Fatalf("Decode long domain = %v; want nil", err)
		}
		if got.After != "record_7" || got.Scope != "scope_2" {
			t.Fatalf("got = %+v; want record_7 in scope_2", got)
		}
		if err := pagetoken.Decode(key, longDomain+"x", tok, &got, now); !errors.Is(err, pagetoken.ErrInvalid) {
			t.Fatalf("Decode wrong long domain = %v; want ErrInvalid", err)
		}
	})

	for _, tc := range []struct {
		name      string
		raw       string
		intoAny   bool
		wantErr   error
		wantAfter string
	}{
		{"invalid json without exp", `{broken`, false, pagetoken.ErrInvalid, ""},
		{"invalid json with exp", `{"exp":1, broken}`, false, pagetoken.ErrInvalid, ""},
		{"expired takes precedence over payload type mismatch", `{"exp":1,"after":123}`, false, pagetoken.ErrExpired, ""},
		{"non-numeric exp is invalid", `{"exp":"soon","after":"record_7"}`, false, pagetoken.ErrInvalid, ""},
		{"uppercase EXP is enforced", `{"EXP":1,"after":"record_7"}`, false, pagetoken.ErrExpired, ""},
		{"unicode-escaped exp is enforced", `{"\u0065xp":1,"after":"record_7"}`, false, pagetoken.ErrExpired, ""},
		{"null exp is ignored", `{"exp":null,"after":"record_7","scope":"s"}`, false, nil, "record_7"},
		{"non-object array into any is invalid", `[1,2,3]`, true, pagetoken.ErrInvalid, ""},
		{"non-object number into any is invalid", `123`, true, pagetoken.ErrInvalid, ""},
		{"string value containing exp decodes", `{"after":"\"exp\"","scope":"s"}`, false, nil, `"exp"`},
		{"leading whitespace json decodes", `  {"after":"record_7","scope":"s"}`, false, nil, "record_7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok := signRawForTest(key, "records", []byte(tc.raw))
			if tc.intoAny {
				var got any
				err := pagetoken.Decode(key, "records", tok, &got, now)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Decode = %v; want %v", err, tc.wantErr)
				}
				return
			}
			var got position
			err := pagetoken.Decode(key, "records", tok, &got, now)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Decode = %v; want %v", err, tc.wantErr)
			}
			if err == nil && got.After != tc.wantAfter {
				t.Fatalf("got.After = %q; want %q", got.After, tc.wantAfter)
			}
		})
	}
}

func TestSealedPageTokenKeyRotationAndEviction(t *testing.T) {
	type position struct {
		After string `json:"after"`
		Scope string `json:"scope"`
	}

	const numKeys = 32 // exceeds bounded cache size (16) to exercise eviction
	keys := make([][]byte, numKeys)
	tokens := make([]string, numKeys)
	for i := range numKeys {
		keys[i] = []byte(fmt.Sprintf("key-%02d-0123456789abcdef0123456789", i))
		tok, err := pagetoken.Seal(keys[i], "records", position{After: fmt.Sprintf("rec_%d", i), Scope: "s"})
		if err != nil {
			t.Fatalf("Seal key %d: %v", i, err)
		}
		tokens[i] = tok
	}

	// Open all tokens in forward and reverse order so evicted keys are re-derived.
	for _, i := range []int{0, 1, 15, 16, 31, 0, 7, 24} {
		var got position
		if err := pagetoken.Open(keys[i], "records", tokens[i], &got); err != nil {
			t.Fatalf("Open key %d: %v", i, err)
		}
		if want := fmt.Sprintf("rec_%d", i); got.After != want {
			t.Fatalf("Open key %d After = %q; want %q", i, got.After, want)
		}
		// Cross-key isolation still holds after eviction/re-insertion.
		other := (i + 1) % numKeys
		if err := pagetoken.Open(keys[other], "records", tokens[i], &got); !errors.Is(err, pagetoken.ErrInvalid) {
			t.Fatalf("Open key %d with key %d = %v; want ErrInvalid", i, other, err)
		}
	}

	// Mutating caller key slice must not corrupt cached AEAD entries.
	mutable := append([]byte(nil), keys[0]...)
	origCopy := append([]byte(nil), keys[0]...)
	tok, err := pagetoken.Seal(mutable, "records", position{After: "rec_mut", Scope: "s"})
	if err != nil {
		t.Fatal(err)
	}
	mutable[0] ^= 0xff
	var got position
	if err := pagetoken.Open(origCopy, "records", tok, &got); err != nil || got.After != "rec_mut" {
		t.Fatalf("Open with original key copy = %+v, %v; want rec_mut", got, err)
	}
	if err := pagetoken.Open(mutable, "records", tok, &got); !errors.Is(err, pagetoken.ErrInvalid) {
		t.Fatalf("Open with mutated key = %v; want ErrInvalid", err)
	}
}

func TestPageTokenConcurrent(t *testing.T) {
	type position struct {
		After string `json:"after"`
		Scope string `json:"scope"`
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	keys := make([][]byte, 24)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("concurrent-key-%02d-0123456789abcdef", i))
	}

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 100 {
				key := keys[(id+iter)%len(keys)]
				want := position{After: fmt.Sprintf("rec_%d_%d", id, iter), Scope: "scope_1"}

				sealed, err := pagetoken.Seal(key, "records", want)
				if err != nil {
					t.Errorf("Seal: %v", err)
					return
				}
				var gotSealed position
				if err := pagetoken.Open(key, "records", sealed, &gotSealed); err != nil || gotSealed != want {
					t.Errorf("Open: got %+v, %v; want %+v", gotSealed, err, want)
					return
				}

				signed, err := pagetoken.Encode(key, "records", want, time.Time{})
				if err != nil {
					t.Errorf("Encode: %v", err)
					return
				}
				var gotSigned position
				if err := pagetoken.Decode(key, "records", signed, &gotSigned, now); err != nil || gotSigned != want {
					t.Errorf("Decode: got %+v, %v; want %+v", gotSigned, err, want)
					return
				}

				expiring, err := pagetoken.Encode(key, "records", want, now.Add(time.Minute))
				if err != nil {
					t.Errorf("Encode expiring: %v", err)
					return
				}
				var gotExp position
				if err := pagetoken.Decode(key, "records", expiring, &gotExp, now); err != nil || gotExp != want {
					t.Errorf("Decode expiring: got %+v, %v; want %+v", gotExp, err, want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

type benchPosition struct {
	Version int    `json:"v"`
	After   string `json:"after"`
	Scope   string `json:"scope"`
	Order   string `json:"order"`
}

func BenchmarkSeal(b *testing.B) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pos := benchPosition{Version: 4, After: "record_0196f8c0", Scope: "scope_default", Order: "accepted_desc"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := pagetoken.Seal(key, "records", pos); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOpen(b *testing.B) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pos := benchPosition{Version: 4, After: "record_0196f8c0", Scope: "scope_default", Order: "accepted_desc"}
	tok, err := pagetoken.Seal(key, "records", pos)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var got benchPosition
		if err := pagetoken.Open(key, "records", tok, &got); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncode(b *testing.B) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pos := benchPosition{Version: 3, After: "record_0196f8c0", Scope: "scope_default", Order: "accepted_desc"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := pagetoken.Encode(key, "records", pos, time.Time{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeWithExpiry(b *testing.B) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pos := benchPosition{Version: 3, After: "record_0196f8c0", Scope: "scope_default", Order: "accepted_desc"}
	exp := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := pagetoken.Encode(key, "records", pos, exp); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecode(b *testing.B) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pos := benchPosition{Version: 3, After: "record_0196f8c0", Scope: "scope_default", Order: "accepted_desc"}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tok, err := pagetoken.Encode(key, "records", pos, time.Time{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var got benchPosition
		if err := pagetoken.Decode(key, "records", tok, &got, now); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeWithExpiry(b *testing.B) {
	key := []byte("0123456789abcdef0123456789abcdef")
	pos := benchPosition{Version: 3, After: "record_0196f8c0", Scope: "scope_default", Order: "accepted_desc"}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tok, err := pagetoken.Encode(key, "records", pos, now.Add(time.Minute))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var got benchPosition
		if err := pagetoken.Decode(key, "records", tok, &got, now); err != nil {
			b.Fatal(err)
		}
	}
}
