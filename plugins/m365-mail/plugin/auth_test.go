package plugin

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

const workers = 8

// tokenSession is a session against fake endpoints; its requests go through c.
func tokenSession(c *Mail, secret string) session {
	return session{
		m:    c,
		end:  endpoints{Login: "https://login.invalid", Graph: "https://graph.invalid"},
		cfg:  config{TenantID: "contoso", Mailbox: "monitoring@example.org"},
		cred: credential{ClientID: "11111111-1111-1111-1111-111111111111", ClientSecret: secret},
	}
}

func isTokenRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token")
}

func reply(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func issued(r *http.Request, token string) *http.Response {
	return reply(r, http.StatusOK, `{"access_token":"`+token+`","expires_in":3600}`)
}

// waitForWaiters blocks until n callers wait on the key's renewal in flight.
func waitForWaiters(t *testing.T, s session, n int) {
	t.Helper()
	key := s.cacheKey()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.m.tokens.mu.Lock()
		got := 0
		if f := s.m.tokens.flights[key]; f != nil {
			got = f.waiters
		}
		s.m.tokens.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d callers wait on the renewal, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func cached(s session) (cachedToken, bool, int) {
	s.m.tokens.mu.Lock()
	defer s.m.tokens.mu.Unlock()
	c, ok := s.m.tokens.entries[s.cacheKey()]
	return c, ok, len(s.m.tokens.flights)
}

func seed(s session, value string, expires time.Time) {
	s.m.tokens.mu.Lock()
	s.m.tokens.entries[s.cacheKey()] = cachedToken{value: value, expires: expires}
	s.m.tokens.mu.Unlock()
}

// Workers finding the token expired at once share one token request.
func TestExpiredTokenWorkersShareOneRenewal(t *testing.T) {
	var posts atomic.Int32
	release := make(chan struct{})
	c := connectorVia(workers, func(r *http.Request) (*http.Response, error) {
		if !isTokenRequest(r) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			return reply(r, http.StatusNotFound, `{}`), nil
		}
		posts.Add(1)
		<-release
		return issued(r, "new"), nil
	})
	s := tokenSession(c, "secret-a")
	seed(s, "old", time.Now().Add(-time.Second))

	tokens := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() { tokens[i], errs[i] = s.token(t.Context()) })
	}
	waitForWaiters(t, s, workers)
	close(release)
	wg.Wait()

	for i := range workers {
		if errs[i] != nil || tokens[i] != "new" {
			t.Fatalf("worker %d: token %q err %v", i, tokens[i], errs[i])
		}
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("%d token requests, want 1", n)
	}
	if entry, ok, flights := cached(s); !ok || entry.value != "new" || flights != 0 {
		t.Fatalf("cache %+v %v, %d flights left", entry, ok, flights)
	}
}

// Workers whose reads are all refused with 401 renew the token once, and each
// read is retried with the renewed token.
func TestRefusedTokenWorkersShareOneRenewal(t *testing.T) {
	var posts, refused atomic.Int32
	allRefused := make(chan struct{})
	release := make(chan struct{})
	c := connectorVia(workers, func(r *http.Request) (*http.Response, error) {
		switch {
		case isTokenRequest(r):
			posts.Add(1)
			<-release
			return issued(r, "new"), nil
		case r.Header.Get("Authorization") == "Bearer old":
			// Every worker reads with the old token before any is refused.
			if refused.Add(1) == workers {
				close(allRefused)
			}
			<-allRefused
			return reply(r, http.StatusUnauthorized, `{"error":{"code":"InvalidAuthenticationToken"}}`), nil
		case r.Header.Get("Authorization") == "Bearer new":
			return reply(r, http.StatusOK, `{"value":[]}`), nil
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL)
		return reply(r, http.StatusBadRequest, `{}`), nil
	})
	s := tokenSession(c, "secret-a")
	seed(s, "old", time.Now().Add(time.Hour))

	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			resp, err := s.do(t.Context(), "https://graph.invalid/v1.0/users/monitoring@example.org/messages")
			if err == nil {
				resp.Body.Close()
			}
			errs[i] = err
		})
	}
	waitForWaiters(t, s, workers)
	close(release)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	if n := posts.Load(); n != 1 {
		t.Fatalf("%d token requests, want 1", n)
	}
	if n := refused.Load(); n != workers {
		t.Fatalf("%d reads refused, want %d", n, workers)
	}
	if entry, ok, flights := cached(s); !ok || entry.value != "new" || flights != 0 {
		t.Fatalf("cache %+v %v, %d flights left", entry, ok, flights)
	}
}

// A late 401 for the old token never evicts the token renewed meanwhile.
func TestAStaleForgetNeverEvictsARenewedToken(t *testing.T) {
	s := tokenSession(New(nil), "secret-a")
	seed(s, "new", time.Now().Add(time.Hour))
	s.forgetToken("old")
	if entry, ok, _ := cached(s); !ok || entry.value != "new" {
		t.Fatalf("a stale forget evicted the renewed token: %+v %v", entry, ok)
	}
	s.forgetToken("new")
	if entry, ok, _ := cached(s); ok {
		t.Fatalf("the refused token is still cached: %+v", entry)
	}
	s.forgetToken("new") // forgetting an absent token is a no-op
}

// Rotating any part of the credential, the tenant or the login endpoint
// changes the cache key, so a rotated secret never reuses the old token.
func TestRotatingTheCredentialChangesTheCacheKey(t *testing.T) {
	c := New(nil)
	base := tokenSession(c, "secret-a")
	if base.cacheKey() != tokenSession(c, "secret-a").cacheKey() {
		t.Fatal("the same credential must share its cache key")
	}
	rotations := map[string]func(*session){
		"client secret":   func(s *session) { s.cred.ClientSecret = "secret-b" },
		"client id":       func(s *session) { s.cred.ClientID = "22222222-2222-2222-2222-222222222222" },
		"certificate":     func(s *session) { s.cred.ClientSecret, s.cred.CertificatePEM = "", "cert" },
		"private key":     func(s *session) { s.cred.PrivateKeyPEM = "key" },
		"tenant":          func(s *session) { s.cfg.TenantID = "fabrikam" },
		"login endpoint":  func(s *session) { s.end.Login = "https://login.example.invalid" },
		"field shuffling": func(s *session) { s.cred.ClientID, s.cred.ClientSecret = s.cred.ClientID+"secret-a", "" },
	}
	for name, rotate := range rotations {
		s := tokenSession(c, "secret-a")
		rotate(&s)
		if s.cacheKey() == base.cacheKey() {
			t.Errorf("rotating the %s keeps the cache key", name)
		}
	}
}

// A waiter stops on its own context while others keep waiting; once the last
// waiter gives up, the renewal is cancelled and the next caller starts afresh.
func TestAWaiterStopsOnItsOwnContextAndAnAbandonedRenewalIsCancelled(t *testing.T) {
	var posts atomic.Int32
	var hang atomic.Bool
	hang.Store(true)
	abandoned := make(chan struct{})
	c := connectorVia(workers, func(r *http.Request) (*http.Response, error) {
		if !isTokenRequest(r) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			return reply(r, http.StatusNotFound, `{}`), nil
		}
		posts.Add(1)
		if hang.Load() {
			<-r.Context().Done()
			close(abandoned)
			return nil, r.Context().Err()
		}
		return issued(r, "fresh"), nil
	})
	s := tokenSession(c, "secret-a")

	ctx1, cancel1 := context.WithCancel(t.Context())
	ctx2, cancel2 := context.WithCancel(t.Context())
	done1, done2 := make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.token(ctx1); done1 <- err }()
	go func() { _, err := s.token(ctx2); done2 <- err }()
	waitForWaiters(t, s, 2)

	cancel1()
	if e := typed(t, <-done1); e.Class != quivrplugin.ClassTransient || e.Code != "token_unavailable" {
		t.Fatalf("cancelled waiter: %+v", e)
	}
	waitForWaiters(t, s, 1) // the other waiter keeps the renewal alive
	select {
	case <-abandoned:
		t.Fatal("the renewal was cancelled while a caller still waits on it")
	default:
	}

	cancel2()
	if e := typed(t, <-done2); e.Class != quivrplugin.ClassTransient {
		t.Fatalf("cancelled waiter: %+v", e)
	}
	select {
	case <-abandoned:
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned renewal was not cancelled")
	}
	if _, ok, flights := cached(s); ok || flights != 0 {
		t.Fatalf("an abandoned renewal left state: cached %v, %d flights", ok, flights)
	}

	hang.Store(false)
	if token, err := s.token(t.Context()); err != nil || token != "fresh" || posts.Load() != 2 {
		t.Fatalf("token %q err %v posts %d; the next caller must start afresh", token, err, posts.Load())
	}
}

// A failed renewal is reported to every waiter, is not cached and does not
// block the next renewal.
func TestAFailedRenewalIsSharedButNotCached(t *testing.T) {
	var posts atomic.Int32
	release := make(chan struct{})
	c := connectorVia(workers, func(r *http.Request) (*http.Response, error) {
		if !isTokenRequest(r) {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			return reply(r, http.StatusNotFound, `{}`), nil
		}
		if posts.Add(1) == 1 {
			<-release
			return reply(r, http.StatusServiceUnavailable, `{}`), nil
		}
		return issued(r, "recovered"), nil
	})
	s := tokenSession(c, "secret-a")

	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() { _, errs[i] = s.token(t.Context()) })
	}
	waitForWaiters(t, s, workers)
	close(release)
	wg.Wait()

	for i, err := range errs {
		if e := typed(t, err); e.Class != quivrplugin.ClassTransient || e.Code != "token_unavailable" {
			t.Fatalf("worker %d: %+v", i, e)
		}
	}
	if _, ok, flights := cached(s); ok || flights != 0 || posts.Load() != 1 {
		t.Fatalf("cached %v, %d flights, %d posts after a failed renewal", ok, flights, posts.Load())
	}
	if token, err := s.token(t.Context()); err != nil || token != "recovered" || posts.Load() != 2 {
		t.Fatalf("token %q err %v posts %d", token, err, posts.Load())
	}
}
