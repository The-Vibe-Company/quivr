package azureblob

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"
)

func testDelegationStore(t *testing.T) *Store {
	t.Helper()
	store, err := newStore(Config{Endpoint: "https://account.blob.example", Container: "objects"}, emulatorCredential{},
		testRoundTripper(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader("")), Request: req,
			}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestBootstrapPrewarmsDelegation(t *testing.T) {
	now := time.Unix(1000, 0).UTC()
	for _, tc := range []struct {
		name    string
		fetch   func(context.Context, service.KeyInfo) (*service.UserDelegationCredential, error)
		wantKey bool
	}{
		{
			name: "success",
			fetch: func(context.Context, service.KeyInfo) (*service.UserDelegationCredential, error) {
				return &service.UserDelegationCredential{}, nil
			},
			wantKey: true,
		},
		{
			name: "failure stays non-fatal",
			fetch: func(context.Context, service.KeyInfo) (*service.UserDelegationCredential, error) {
				return nil, errors.New("delegation unavailable")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := testDelegationStore(t)
			store.now = func() time.Time { return now }
			var fetches atomic.Int32
			store.fetchDelegation = func(ctx context.Context, info service.KeyInfo) (*service.UserDelegationCredential, error) {
				fetches.Add(1)
				return tc.fetch(ctx, info)
			}
			if err := store.Bootstrap(t.Context()); err != nil {
				t.Fatalf("Bootstrap returned %v, want nil", err)
			}
			if got := fetches.Load(); got != 1 {
				t.Fatalf("Bootstrap fetched %d delegation keys, want 1", got)
			}
			if cached := store.delegation.Load(); (cached != nil) != tc.wantKey {
				t.Fatalf("cached delegation key present=%t, want %t", cached != nil, tc.wantKey)
			}
		})
	}
}

func TestSigningCredentialProactivelyRefreshesOnce(t *testing.T) {
	store := testDelegationStore(t)
	now := time.Unix(1000, 0).UTC()
	store.now = func() time.Time { return now }
	cached := &service.UserDelegationCredential{}
	store.delegation.Store(&delegationKey{credential: cached, expiry: now.Add(10 * time.Minute)})

	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRefresh := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRefresh)
	var fetches atomic.Int32
	replacement := &service.UserDelegationCredential{}
	store.fetchDelegation = func(ctx context.Context, _ service.KeyInfo) (*service.UserDelegationCredential, error) {
		if fetches.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return replacement, nil
	}

	expires := now.Add(time.Minute)
	got, err := store.signingCredential(t.Context(), expires)
	if err != nil || got != cached {
		t.Fatalf("first signer returned %p, %v; want cached %p", got, err, cached)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background refresh did not start")
	}
	for range 10 {
		if got, err := store.signingCredential(t.Context(), expires); err != nil || got != cached {
			t.Fatalf("concurrent signer returned %p, %v; want cached %p", got, err, cached)
		}
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("proactive refresh fetched %d keys, want 1", got)
	}
	releaseRefresh()
	for store.refreshing.Load() {
		runtime.Gosched()
	}
	if updated := store.delegation.Load(); updated == nil || updated.credential != replacement {
		t.Fatalf("cached key after refresh = %v, want replacement", updated)
	}
}

func TestSigningCredentialServesCacheAfterBackgroundFailure(t *testing.T) {
	store := testDelegationStore(t)
	now := time.Unix(1000, 0).UTC()
	store.now = func() time.Time { return now }
	cached := &service.UserDelegationCredential{}
	store.delegation.Store(&delegationKey{credential: cached, expiry: now.Add(10 * time.Minute)})

	finished := make(chan struct{})
	var finishOnce sync.Once
	store.fetchDelegation = func(context.Context, service.KeyInfo) (*service.UserDelegationCredential, error) {
		finishOnce.Do(func() { close(finished) })
		return nil, errors.New("delegation unavailable")
	}
	if got, err := store.signingCredential(t.Context(), now.Add(time.Minute)); err != nil || got != cached {
		t.Fatalf("signer returned %p, %v; want cached %p", got, err, cached)
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("background refresh did not finish")
	}
	if got, err := store.signingCredential(t.Context(), now.Add(time.Minute)); err != nil || got != cached {
		t.Fatalf("signer after failed refresh returned %p, %v; want cached %p", got, err, cached)
	}
}

func TestSigningCredentialRefreshesSynchronouslyWhenExpired(t *testing.T) {
	store := testDelegationStore(t)
	now := time.Unix(1000, 0).UTC()
	store.now = func() time.Time { return now }
	stale := &service.UserDelegationCredential{}
	store.delegation.Store(&delegationKey{credential: stale, expiry: now.Add(2 * time.Minute)})

	replacement := &service.UserDelegationCredential{}
	var fetches atomic.Int32
	store.fetchDelegation = func(context.Context, service.KeyInfo) (*service.UserDelegationCredential, error) {
		fetches.Add(1)
		return replacement, nil
	}
	got, err := store.signingCredential(t.Context(), now.Add(time.Minute))
	if err != nil || got != replacement {
		t.Fatalf("signer returned %p, %v; want replacement %p", got, err, replacement)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("expired signer fetched %d keys, want 1", got)
	}
	if store.refreshing.Load() {
		t.Fatal("expired signer left a background refresh running")
	}
	if updated := store.delegation.Load(); updated == nil || updated.credential != replacement {
		t.Fatalf("cached key after refresh = %v, want replacement", updated)
	}
}

func TestCloseCancelsBackgroundRefresh(t *testing.T) {
	store := testDelegationStore(t)
	now := time.Unix(1000, 0).UTC()
	store.now = func() time.Time { return now }
	store.delegation.Store(&delegationKey{credential: &service.UserDelegationCredential{}, expiry: now.Add(10 * time.Minute)})

	started := make(chan struct{})
	stopped := make(chan struct{})
	store.fetchDelegation = func(ctx context.Context, _ service.KeyInfo) (*service.UserDelegationCredential, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}
	if _, err := store.signingCredential(t.Context(), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("background refresh did not start")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel the background refresh")
	}
}

func TestNewStoreTunesHTTP1Pool(t *testing.T) {
	transport := &http.Transport{}
	store, err := newStore(Config{Endpoint: "https://account.blob.example", Container: "objects"}, emulatorCredential{}, transport)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if transport.ForceAttemptHTTP2 {
		t.Fatal("Azure Blob transport must use HTTP/1.1")
	}
	if transport.IdleConnTimeout != 5*time.Minute {
		t.Fatalf("IdleConnTimeout = %v, want 5m", transport.IdleConnTimeout)
	}
	if transport.MaxIdleConnsPerHost != blobHTTP1Connections || transport.MaxConnsPerHost != blobHTTP1Connections {
		t.Fatalf("connection pool = %d idle / %d total, want %d",
			transport.MaxIdleConnsPerHost, transport.MaxConnsPerHost, blobHTTP1Connections)
	}
}
