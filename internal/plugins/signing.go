package plugins

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// EnvSigningKeys maps plugin ids to independent key rings. Secrets are
// deployment environment values, never registration metadata.
const EnvSigningKeys = "QUIVR_ENGINE_PLUGIN_KEYS"
const EnvPluginSigningKeys = "QUIVR_PLUGIN_SIGNING_KEYS"

var ErrSigningKeys = errors.New("plugin signing keys unavailable or invalid")

// NewSigningKeys provisions an ephemeral secret for a locally launched plugin.
func NewSigningKeys() (SigningKeys, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return SigningKeys{}, ErrSigningKeys
	}
	return SigningKeys{Active: "local", Keys: []SigningKey{{ID: "local", Secret: base64.RawURLEncoding.EncodeToString(secret)}}}, nil
}

// SigningKey is one HS256 key with an optional bounded verification window.
type SigningKey struct {
	ID        string `json:"id"`
	Secret    string `json:"secret"`
	NotBefore int64  `json:"not_before,omitempty"`
	NotAfter  int64  `json:"not_after,omitempty"`
}

// SigningKeys selects the engine's active key. Plugins verify every key whose
// validity window includes the current instant, allowing rolling rotation.
type SigningKeys struct {
	Active string       `json:"active"`
	Keys   []SigningKey `json:"keys"`

	prepared *preparedSigningKey
}

type preparedSigningKey struct {
	key    SigningKey
	secret []byte
	header string
}

func (k SigningKey) validAt(now int64) bool {
	return now >= k.NotBefore && (k.NotAfter == 0 || now < k.NotAfter)
}

// ParseSigningKeys deliberately returns a constant error: malformed secret
// configuration must never leak into logs or public diagnostics.
func ParseSigningKeys(raw []byte) (SigningKeys, error) {
	return parseSigningKeys(raw, false)
}

func parseSigningKeys(raw []byte, prepare bool) (SigningKeys, error) {
	var ring SigningKeys
	if jsonv2.Unmarshal(raw, &ring, jsonv2.RejectUnknownMembers(true)) != nil || len(ring.Keys) == 0 || len(ring.Keys) > 16 || ring.Active == "" {
		return SigningKeys{}, ErrSigningKeys
	}
	seen := map[string]bool{}
	var fields struct {
		Keys []map[string]json.RawMessage `json:"keys"`
	}
	if jsonv2.Unmarshal(raw, &fields) != nil {
		return SigningKeys{}, ErrSigningKeys
	}
	var active SigningKey
	var activeSecret []byte
	for i, key := range ring.Keys {
		if bytes.Equal(bytes.TrimSpace(fields.Keys[i]["not_before"]), []byte("null")) || bytes.Equal(bytes.TrimSpace(fields.Keys[i]["not_after"]), []byte("null")) {
			return SigningKeys{}, ErrSigningKeys
		}
		secret, err := base64.RawURLEncoding.Strict().DecodeString(key.Secret)
		if err != nil || base64.RawURLEncoding.EncodeToString(secret) != key.Secret || len(secret) < 32 || key.ID == "" || seen[key.ID] || key.NotBefore < 0 || key.NotAfter < 0 || key.NotAfter != 0 && key.NotAfter <= key.NotBefore {
			return SigningKeys{}, ErrSigningKeys
		}
		seen[key.ID] = true
		if key.ID == ring.Active {
			active, activeSecret = key, secret
		}
	}
	if activeSecret == nil {
		return SigningKeys{}, ErrSigningKeys
	}
	if prepare {
		ring.prepared = &preparedSigningKey{key: active, secret: activeSecret, header: encodeEngineHeader(active.ID)}
	}
	return ring, nil
}

// ParseEngineSigningKeys checks the complete deployment map at startup.
func ParseEngineSigningKeys(raw []byte, now time.Time) (map[string]SigningKeys, error) {
	all, err := decodeEngineSigningKeys(raw)
	if err != nil {
		return nil, err
	}
	rings := make(map[string]SigningKeys, len(all))
	for id, rawRing := range all {
		ring, err := ParseSigningKeys(rawRing)
		if id == "" || err != nil || ring.activeAt(now).ID == "" {
			return nil, ErrSigningKeys
		}
		rings[id] = ring
	}
	return rings, nil
}

// EngineSigningKeys resolves one plugin's secret ring, including registry pins.
func EngineSigningKeys(id string) (SigningKeys, error) {
	ring, err := engineSigningKeys(id)
	// Callers may edit their ring. The cache and request contexts share its
	// original slice, so only give callers a copy.
	ring.Keys = slices.Clone(ring.Keys)
	return ring, err
}

type engineSigningSource struct {
	value string
	path  string
	file  os.FileInfo
}

type engineSigningSnapshot struct {
	source engineSigningSource
	rings  map[string]SigningKeys
}

var engineSigningCache atomic.Pointer[engineSigningSnapshot]

func engineSigningKeys(id string) (SigningKeys, error) {
	ring, ok := loadEngineSigningKeys()[id]
	if !ok {
		return SigningKeys{}, ErrSigningKeys
	}
	return ring, nil
}

func currentEngineSigningSource() (engineSigningSource, error) {
	value := os.Getenv(EnvSigningKeys)
	path := os.Getenv(EnvSigningKeys + "_FILE")
	if path == "" {
		return engineSigningSource{value: value}, nil
	}
	if value != "" {
		return engineSigningSource{}, ErrSigningKeys
	}
	info, err := os.Stat(path)
	if err != nil {
		return engineSigningSource{}, ErrSigningKeys
	}
	return engineSigningSource{path: path, file: info}, nil
}

func sameSigningFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size() && a.Mode() == b.Mode()
}

func (s *engineSigningSnapshot) matches(source engineSigningSource) bool {
	if s == nil || s.source.path != source.path || s.source.value != source.value {
		return false
	}
	return source.file == nil || sameSigningFile(s.source.file, source.file)
}

func (s *engineSigningSource) read() ([]byte, error) {
	if s.file == nil {
		return []byte(s.value), nil
	}
	file, err := os.Open(s.path)
	if err != nil {
		return nil, ErrSigningKeys
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return nil, ErrSigningKeys
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, ErrSigningKeys
	}
	// Use the opened file's identity in case a rotation occurred between
	// stat and open. Reject in-place edits observed during the read.
	after, err := file.Stat()
	if err != nil || !sameSigningFile(before, after) {
		return nil, ErrSigningKeys
	}
	s.file = after
	return raw, nil
}

func loadEngineSigningKeys() map[string]SigningKeys {
	source, err := currentEngineSigningSource()
	if err != nil {
		return nil
	}
	snapshot := engineSigningCache.Load()
	if snapshot.matches(source) {
		return snapshot.rings
	}
	raw, err := source.read()
	if err != nil {
		return nil
	}
	all, _ := decodeEngineSigningKeys(raw)
	rings := make(map[string]SigningKeys, len(all))
	for id, rawRing := range all {
		ring, err := parseSigningKeys(rawRing, true)
		if err != nil {
			// Runtime lookup has always validated the requested ring separately.
			continue
		}
		rings[id] = ring
	}
	if source.file == nil || source.file.Mode().IsRegular() {
		// Publish an immutable snapshot without replacing one installed by
		// a concurrent lookup while we were loading this version.
		engineSigningCache.CompareAndSwap(snapshot, &engineSigningSnapshot{source: source, rings: rings})
	}
	return rings
}

func decodeEngineSigningKeys(raw []byte) (map[string]json.RawMessage, error) {
	var all map[string]json.RawMessage
	if jsonv2.Unmarshal(raw, &all) != nil || all == nil {
		return nil, ErrSigningKeys
	}
	return all, nil
}

func (ring SigningKeys) activeAt(now time.Time) SigningKey {
	for _, key := range ring.Keys {
		if key.ID == ring.Active && key.validAt(now.Unix()) {
			return key
		}
	}
	return SigningKey{}
}

type engineTokenHeader struct {
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
	Type      string `json:"typ"`
}

func encodeEngineHeader(keyID string) string {
	header, _ := json.Marshal(engineTokenHeader{Algorithm: "HS256", KeyID: keyID, Type: "quivr-engine+jwt"})
	return base64.RawURLEncoding.EncodeToString(header)
}

type engineTokenClaims struct {
	Audience     string `json:"aud"`
	BodySHA256   string `json:"body_sha256"`
	Contribution string `json:"contribution"`
	ExpiresAt    int64  `json:"exp"`
	IssuedAt     int64  `json:"iat"`
	Method       string `json:"method"`
	PluginID     string `json:"plugin_id"`
	Target       string `json:"target"`
}

// EngineToken binds exact request bytes and the operation to a plugin audience.
// Tokens last at most 60 seconds and are issued separately for every request.
func EngineToken(ring SigningKeys, pluginID, method, target string, body []byte, now time.Time, expiry time.Time) (string, error) {
	if expiry.After(now.Add(time.Minute)) {
		expiry = now.Add(time.Minute)
	}
	if expiry.Unix() <= now.Unix() {
		return "", ErrSigningKeys
	}
	selected := ring.activeAt(now)
	var secret []byte
	var header string
	// Honor edits to returned rings and keep supporting manually built rings.
	if prepared := ring.prepared; prepared != nil && prepared.key == selected {
		secret, header = prepared.secret, prepared.header
	} else {
		var err error
		secret, err = base64.RawURLEncoding.Strict().DecodeString(selected.Secret)
		if err != nil || len(secret) < 32 {
			return "", ErrSigningKeys
		}
		header = encodeEngineHeader(selected.ID)
	}
	contribution := "discovery"
	path := strings.SplitN(target, "?", 2)[0]
	if parts := strings.Split(path, "/"); len(parts) >= 4 && parts[1] == "v0" && parts[2] == "contributions" {
		contribution = parts[3]
	}
	sum := sha256.Sum256(body)
	claims, _ := json.Marshal(engineTokenClaims{
		Audience:     pluginID,
		BodySHA256:   hex.EncodeToString(sum[:]),
		Contribution: contribution,
		ExpiresAt:    expiry.Unix(),
		IssuedAt:     now.Unix(),
		Method:       method,
		PluginID:     pluginID,
		Target:       target,
	})
	input := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

type signingContextKey struct{}
type requestSigning struct {
	id   string
	ring SigningKeys
}

// WithRequestSigning scopes signing to one peer and to this call tree only.
func WithRequestSigning(ctx context.Context, id string, ring SigningKeys) context.Context {
	return context.WithValue(ctx, signingContextKey{}, requestSigning{id, ring})
}

// SignHTTPRequest is shared by discovery and every Contribution transport.
func SignHTTPRequest(req *http.Request, body []byte) error {
	signer, ok := req.Context().Value(signingContextKey{}).(requestSigning)
	if !ok {
		return nil
	}
	now := time.Now()
	expiry := now.Add(time.Minute)
	token, err := EngineToken(signer.ring, signer.id, req.Method, req.URL.RequestURI(), body, now, expiry)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// SigningContext preserves the unsigned compatibility path only for a pin
// whose declared API cannot negotiate signed_calls.
func SigningContext(ctx context.Context, pin *Pin) (context.Context, error) {
	if !pin.Speaks(FeatureSignedCalls) {
		return ctx, nil
	}
	ring, err := engineSigningKeys(pin.Manifest.ID)
	if err != nil {
		return ctx, err
	}
	return WithRequestSigning(ctx, pin.Manifest.ID, ring), nil
}
