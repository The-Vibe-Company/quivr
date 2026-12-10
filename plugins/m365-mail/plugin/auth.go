package plugin

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// credential is the decrypted Deposited Credential: a client secret or a
// certificate with its private key. It lives only for one Fetch.
type credential struct {
	ClientID       string `json:"client_id"`
	ClientSecret   string `json:"client_secret"`
	CertificatePEM string `json:"certificate_pem"`
	PrivateKeyPEM  string `json:"private_key_pem"`
}

func parseCredential(raw quivrplugin.Credential) (credential, error) {
	var c credential
	if raw.Decode(&c) != nil || c.ClientID == "" || (c.ClientSecret == "") == (c.CertificatePEM == "") {
		return c, errors.New("invalid m365_mail credential")
	}
	return c, nil
}

// tokenCache keeps app-only access tokens in process memory only, keyed by a
// digest of the endpoint, tenant and credential: rotating the credential
// changes the key, so the next run uses the new secret.
//
// Renewals are coalesced per key: concurrent callers missing the cache (an
// expired token, or a token refused with 401 and forgotten) share one token
// request instead of each posting the credential to the identity platform.
type tokenCache struct {
	mu      sync.Mutex
	entries map[string]cachedToken
	flights map[string]*tokenFlight
}

type cachedToken struct {
	value   string
	expires time.Time
}

// tokenFlight is one token request shared by every caller waiting on its key.
// It runs detached from any single caller's context and is cancelled once its
// last waiter gives up. value and err are written before done is closed.
type tokenFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	value   string
	err     error
}

func newTokenCache() *tokenCache {
	return &tokenCache{entries: map[string]cachedToken{}, flights: map[string]*tokenFlight{}}
}

// tokenMargin renews a token this long before it expires.
const tokenMargin = 5 * time.Minute

func (s session) cacheKey() string {
	h := sha256.New()
	for _, part := range []string{s.end.Login, s.cfg.TenantID, s.cred.ClientID, s.cred.ClientSecret, s.cred.CertificatePEM, s.cred.PrivateKeyPEM} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// forgetToken drops the cached token only while it is still the refused one:
// a worker reporting a stale 401 must not evict a token another worker has
// just renewed.
func (s session) forgetToken(stale string) {
	key := s.cacheKey()
	c := s.m.tokens
	c.mu.Lock()
	if cached, ok := c.entries[key]; ok && cached.value == stale {
		delete(c.entries, key)
	}
	c.mu.Unlock()
}

// token returns a cached or newly issued access token. Callers missing the
// cache join the key's renewal in flight, or start it; each stops waiting when
// its own context ends.
func (s session) token(ctx context.Context) (string, error) {
	key := s.cacheKey()
	c := s.m.tokens
	c.mu.Lock()
	if cached, ok := c.entries[key]; ok && time.Now().Before(cached.expires) {
		c.mu.Unlock()
		return cached.value, nil
	}
	f := c.flights[key]
	if f == nil {
		fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &tokenFlight{done: make(chan struct{}), cancel: cancel}
		c.flights[key] = f
		go s.renew(fctx, key, f)
	}
	f.waiters++
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.value, f.err
	case <-ctx.Done():
		c.mu.Lock()
		f.waiters--
		if f.waiters == 0 && c.flights[key] == f {
			// Nobody waits any more: abandon the request so the next caller
			// starts afresh rather than joining a cancelled one.
			delete(c.flights, key)
			f.cancel()
		}
		c.mu.Unlock()
		return "", transientError("token_unavailable")
	}
}

// renew performs the flight's token request, caches a success and releases
// the waiters. A failure is shared with the current waiters but not cached.
func (s session) renew(ctx context.Context, key string, f *tokenFlight) {
	defer f.cancel()
	value, expires, err := s.requestToken(ctx)
	c := s.m.tokens
	c.mu.Lock()
	if c.flights[key] == f {
		delete(c.flights, key)
		if err == nil {
			c.entries[key] = cachedToken{value: value, expires: expires}
		}
	}
	f.value, f.err = value, err
	c.mu.Unlock()
	close(f.done)
}

// requestToken asks the identity platform for an app-only access token.
func (s session) requestToken(ctx context.Context) (string, time.Time, error) {
	tokenURL := s.end.Login + "/" + url.PathEscape(s.cfg.TenantID) + "/oauth2/v2.0/token"
	form := url.Values{"client_id": {s.cred.ClientID}, "scope": {"https://graph.microsoft.com/.default"}, "grant_type": {"client_credentials"}}
	if s.cred.ClientSecret != "" {
		form.Set("client_secret", s.cred.ClientSecret)
	} else {
		assertion, err := clientAssertion(s.cred, tokenURL, time.Now())
		if err != nil {
			return "", time.Time{}, accessError("invalid_certificate")
		}
		form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
		form.Set("client_assertion", assertion)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, sourceError("invalid_config")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.m.client.Do(req)
	if err != nil {
		return "", time.Time{}, transientError("token_unavailable")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return "", time.Time{}, transientError("token_unavailable").WithRetryAfter(retryAfter(resp.Header.Get("Retry-After")))
	}
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, tokenError(body)
	}
	var issued struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.Unmarshal(body, &issued) != nil || issued.AccessToken == "" {
		return "", time.Time{}, transientError("token_unavailable")
	}
	return issued.AccessToken, time.Now().Add(time.Duration(issued.ExpiresIn)*time.Second - tokenMargin), nil
}

// tokenError maps Microsoft identity platform (AADSTS) codes to stable health
// codes. The response body is never propagated: it may echo request data.
func tokenError(body []byte) error {
	var e struct {
		Error string `json:"error"`
		Codes []int  `json:"error_codes"`
	}
	_ = json.Unmarshal(body, &e)
	for _, code := range e.Codes {
		switch code {
		case 7000222:
			return accessError("secret_expired")
		case 7000215, 700027, 700024, 7000274:
			return accessError("invalid_client_credential")
		case 700016:
			return accessError("app_not_found")
		case 90002, 90023:
			return accessError("tenant_not_found")
		case 65001, 7000112, 700025:
			return accessError("consent_missing")
		}
	}
	return accessError("token_refused")
}

// clientAssertion builds the certificate credential JWT: PS256, x5t#S256
// thumbprint, audience = token endpoint, issuer = subject = client id.
func clientAssertion(c credential, audience string, now time.Time) (string, error) {
	certBlock, _ := pem.Decode([]byte(c.CertificatePEM))
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		return "", errors.New("certificate_pem")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return "", err
	}
	keyBlock, _ := pem.Decode([]byte(c.PrivateKeyPEM))
	if keyBlock == nil {
		return "", errors.New("private_key_pem")
	}
	var key *rsa.PrivateKey
	if parsed, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err == nil {
		key, _ = parsed.(*rsa.PrivateKey)
	} else if parsed, err := x509.ParsePKCS1PrivateKey(keyBlock.Bytes); err == nil {
		key = parsed
	}
	if key == nil {
		return "", errors.New("private key must be RSA")
	}
	thumb := sha256.Sum256(cert.Raw)
	jti := make([]byte, 16)
	if _, err = rand.Read(jti); err != nil {
		return "", err
	}
	header, _ := json.Marshal(map[string]string{"alg": "PS256", "typ": "JWT", "x5t#S256": base64.RawURLEncoding.EncodeToString(thumb[:])})
	claims, _ := json.Marshal(map[string]any{"aud": audience, "iss": c.ClientID, "sub": c.ClientID, "jti": hex.EncodeToString(jti), "nbf": now.Unix(), "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix()})
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPSS(rand.Reader, key, crypto.SHA256, digest[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	if err != nil {
		return "", err
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
