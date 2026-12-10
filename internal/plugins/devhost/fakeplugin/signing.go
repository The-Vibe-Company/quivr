package fakeplugin

import (
	"bytes"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
)

// authenticate checks the canonical engine tokens used by the local contract
// fixtures. The SDK conformance suite covers the general-purpose verifiers.
func authenticate(next http.Handler, id string, ring plugins.SigningKeys) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v0/health" {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || !validEngineRequest(r, body, id, ring) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"invalid_engine_token","message":"invalid engine token","retryable":false}`)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

func validEngineRequest(r *http.Request, body []byte, id string, ring plugins.SigningKeys) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(token, ".")
	if !ok || len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var times struct {
		Issued  int64 `json:"iat"`
		Expires int64 `json:"exp"`
	}
	if err != nil || json.Unmarshal(payload, &times) != nil {
		return false
	}
	now := time.Now().Unix()
	if times.Issued < 0 || times.Issued > now || times.Expires <= now {
		return false
	}
	want, err := plugins.EngineToken(ring, id, r.Method, r.URL.RequestURI(), body, time.Unix(times.Issued, 0), time.Unix(times.Expires, 0))
	return err == nil && hmac.Equal([]byte(token), []byte(want))
}
