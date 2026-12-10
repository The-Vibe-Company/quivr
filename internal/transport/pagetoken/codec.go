// Package pagetoken signs opaque list positions in separate route domains.
// Payload shapes belong to callers so existing tokens survive codec changes.
package pagetoken

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrInvalid = errors.New("invalid page token")
	ErrExpired = errors.New("expired page token")
)

const (
	sealedPrefix  = "sealed."
	maxCachedKeys = 16
	encodedSigLen = 43 // base64.RawURLEncoding.EncodedLen(sha256.Size)
)

var (
	sealKeyInfo         = []byte("quivr/page-token-seal/v1")
	domainSep           = []byte{0}
	unicodeEscapePrefix = []byte(`\u`)
	strictRawURL        = base64.RawURLEncoding.Strict()
)

type pooledHMAC struct {
	h   hash.Hash
	buf [64]byte
	sum [sha256.Size]byte
}

type cachedKey struct {
	keyHash  [sha256.Size]byte
	aeadOnce sync.Once
	aead     cipher.AEAD
	hmacPool sync.Pool
}

func (c *cachedKey) cipher(key []byte) cipher.AEAD {
	c.aeadOnce.Do(func() {
		// AES-256 and its 128-bit block size are fixed, so construction
		// cannot fail. GCM generates and prepends a fresh nonce to every token.
		h := hmac.New(sha256.New, key)
		h.Write(sealKeyInfo)
		block, _ := aes.NewCipher(h.Sum(nil))
		c.aead, _ = cipher.NewGCMWithRandomNonce(block)
	})
	return c.aead
}

var (
	keyCache   atomic.Pointer[[]*cachedKey]
	keyCacheMu sync.Mutex
)

func cachedKeyFor(key []byte) *cachedKey {
	keyHash := sha256.Sum256(key)
	if entries := keyCache.Load(); entries != nil {
		for _, e := range *entries {
			if e.keyHash == keyHash {
				return e
			}
		}
	}

	keyCacheMu.Lock()
	defer keyCacheMu.Unlock()

	var current []*cachedKey
	if entries := keyCache.Load(); entries != nil {
		current = *entries
		for _, e := range current {
			if e.keyHash == keyHash {
				return e
			}
		}
	}

	entry := &cachedKey{keyHash: keyHash}
	next := make([]*cachedKey, 0, min(len(current)+1, maxCachedKeys))
	if len(current) >= maxCachedKeys {
		next = append(next, current[len(current)-maxCachedKeys+1:]...)
	} else {
		next = append(next, current...)
	}
	next = append(next, entry)
	keyCache.Store(&next)
	return entry
}

// Encode preserves payload bytes for tokens without an expiry. An optional
// expiry is included in the signed JSON object as exp (UTC Unix seconds).
func Encode(key []byte, domain string, payload any, expiresAt time.Time) (string, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if !expiresAt.IsZero() {
		b, err = appendExpiry(b, expiresAt)
		if err != nil {
			return "", err
		}
	}
	sig := sign(key, domain, b)
	encLen := base64.RawURLEncoding.EncodedLen(len(b))
	sigLen := base64.RawURLEncoding.EncodedLen(len(sig))
	buf := make([]byte, encLen+1+sigLen)
	base64.RawURLEncoding.Encode(buf[:encLen], b)
	buf[encLen] = '.'
	base64.RawURLEncoding.Encode(buf[encLen+1:], sig[:])
	return string(buf), nil
}

// appendExpiry injects "exp":<unix> into a compacted JSON object produced by
// json.Marshal without an intermediate map round-trip when no exp key exists.
func appendExpiry(b []byte, expiresAt time.Time) ([]byte, error) {
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' {
		return nil, ErrInvalid
	}
	if canSkipExpiryCheck(b) {
		out := b[:len(b)-1]
		if len(out) > 1 {
			out = append(out, `,"exp":`...)
		} else {
			out = append(out, `"exp":`...)
		}
		out = strconv.AppendInt(out, expiresAt.Unix(), 10)
		return append(out, '}'), nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(b, &object); err != nil || object == nil {
		return nil, ErrInvalid
	}
	object["exp"] = strconv.AppendInt(nil, expiresAt.Unix(), 10)
	return json.Marshal(object)
}

// Decode authenticates before interpreting the payload. Callers then check
// their version and scope/filter binding, preserving route-specific errors.
// now is the time of the read, shared by all checks for that request.
func Decode(key []byte, domain, token string, payload any, now time.Time) error {
	encoded, signature, ok := strings.Cut(token, ".")
	if !ok {
		return ErrInvalid
	}
	b, e1 := base64.RawURLEncoding.DecodeString(encoded)
	if e1 != nil {
		return ErrInvalid
	}
	var sigBuf [sha256.Size]byte
	var sig []byte
	if len(signature) == encodedSigLen {
		var encSig [encodedSigLen]byte
		copy(encSig[:], signature)
		n, err := base64.RawURLEncoding.Decode(sigBuf[:], encSig[:])
		if err != nil || n != sha256.Size {
			return ErrInvalid
		}
		sig = sigBuf[:]
	} else {
		var err error
		sig, err = base64.RawURLEncoding.DecodeString(signature)
		if err != nil || len(sig) != sha256.Size {
			return ErrInvalid
		}
	}
	expected := sign(key, domain, b)
	if !hmac.Equal(sig, expected[:]) {
		return ErrInvalid
	}
	if !canSkipExpiryCheck(b) {
		var expiration struct {
			Expires *int64 `json:"exp"`
		}
		if json.Unmarshal(b, &expiration) != nil {
			return ErrInvalid
		}
		if expiration.Expires != nil && now.Unix() >= *expiration.Expires {
			return ErrExpired
		}
	}
	if json.Unmarshal(b, payload) != nil {
		return ErrInvalid
	}
	return nil
}

// canSkipExpiryCheck reports whether b begins with a JSON object and cannot
// contain a JSON key matching "exp" (case-insensitively or via \u escapes).
// When true, decoding into the expiration probe struct is guaranteed to be a
// no-op for valid JSON, and invalid JSON is still caught by the caller payload
// unmarshal.
func canSkipExpiryCheck(b []byte) bool {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	if i >= len(b) || b[i] != '{' {
		return false
	}
	rest := b[i:]
	if bytes.IndexByte(rest, '\\') >= 0 && bytes.Contains(rest, unicodeEscapePrefix) {
		return false
	}
	for {
		j := bytes.IndexByte(rest, '"')
		if j < 0 || j+4 >= len(rest) {
			return true
		}
		if (rest[j+1]|0x20) == 'e' &&
			(rest[j+2]|0x20) == 'x' &&
			(rest[j+3]|0x20) == 'p' &&
			rest[j+4] == '"' {
			return false
		}
		rest = rest[j+1:]
	}
}

func sign(key []byte, domain string, payload []byte) [sha256.Size]byte {
	entry := cachedKeyFor(key)
	p, _ := entry.hmacPool.Get().(*pooledHMAC)
	if p == nil {
		p = &pooledHMAC{h: hmac.New(sha256.New, key)}
	}
	if len(domain) < len(p.buf) {
		n := copy(p.buf[:], domain)
		p.buf[n] = 0
		p.h.Write(p.buf[:n+1])
	} else {
		p.h.Write([]byte(domain))
		p.h.Write(domainSep)
	}
	p.h.Write(payload)
	p.h.Sum(p.sum[:0])
	out := p.sum
	clear(p.sum[:])
	p.h.Reset()
	entry.hmacPool.Put(p)
	return out
}

// Seal authenticates and conceals positions that may contain identities the
// caller was not authorized to see. The prefix distinguishes encrypted tokens
// from signed tokens issued before confidential positions were needed.
func Seal(key []byte, domain string, payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sealed := pageCipher(key).Seal(nil, nil, raw, []byte(domain))
	buf := make([]byte, len(sealedPrefix)+base64.RawURLEncoding.EncodedLen(len(sealed)))
	copy(buf, sealedPrefix)
	base64.RawURLEncoding.Encode(buf[len(sealedPrefix):], sealed)
	return string(buf), nil
}

func Open(key []byte, domain, token string, payload any) error {
	encoded, ok := strings.CutPrefix(token, sealedPrefix)
	if !ok {
		return ErrInvalid
	}
	sealed, err := strictRawURL.DecodeString(encoded)
	if err != nil {
		return ErrInvalid
	}
	raw, err := pageCipher(key).Open(nil, nil, sealed, []byte(domain))
	if err != nil || json.Unmarshal(raw, payload) != nil {
		return ErrInvalid
	}
	return nil
}

func pageCipher(key []byte) cipher.AEAD {
	return cachedKeyFor(key).cipher(key)
}
