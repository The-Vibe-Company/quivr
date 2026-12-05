package weaviate_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

func TestDefaultClientRetainsConnectionsForConcurrentIndexRequests(t *testing.T) {
	store := weaviate.New("http://index.test")
	transport := store.Client.Transport
	for {
		unwrapper, ok := transport.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			break
		}
		transport = unwrapper.Unwrap()
	}
	pool, ok := transport.(*http.Transport)
	if !ok {
		t.Fatalf("index transport = %T, want an HTTP pool", transport)
	}
	if pool.MaxIdleConns != 512 || pool.MaxIdleConnsPerHost != 128 || pool.IdleConnTimeout != 90*time.Second {
		t.Fatalf("idle pool total=%d per host=%d timeout=%s, want 512, 128, 90s", pool.MaxIdleConns, pool.MaxIdleConnsPerHost, pool.IdleConnTimeout)
	}

	// Unwrap must also reach *http.Transport when authTransport wraps the pool.
	authed := weaviate.New("http://index.test", "fixture-api-key")
	authedTransport := authed.Client.Transport
	for {
		unwrapper, ok := authedTransport.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			break
		}
		authedTransport = unwrapper.Unwrap()
	}
	if _, ok := authedTransport.(*http.Transport); !ok {
		t.Fatalf("authenticated index transport = %T, want *http.Transport", authedTransport)
	}
}

func TestDefaultClientUsesCustomRoundTripper(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	requests := 0
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Method != http.MethodGet || req.URL.Path != "/v1/.well-known/ready" {
			t.Errorf("readiness request = %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	store := weaviate.New("http://index.test")
	if err := store.Ready(t.Context()); err != nil || requests != 1 {
		t.Fatalf("ready error=%v custom transport requests=%d, want one successful request", err, requests)
	}
}

func TestStoreHTTPFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		err    error
		want   workqueue.Congestion
	}{
		{name: "redirect refused", status: http.StatusFound},
		{name: "client error", err: errors.New("invalid request")},
		{name: "connection refused", err: syscall.ECONNREFUSED, want: workqueue.DependencyUnavailable},
		{name: "connection reset", err: syscall.ECONNRESET, want: workqueue.DependencyUnavailable},
		{name: "end of stream", err: io.EOF, want: workqueue.DependencyUnavailable},
		{name: "request timeout", status: http.StatusRequestTimeout, want: workqueue.DependencyTimeout},
		{name: "gateway timeout", status: http.StatusGatewayTimeout, want: workqueue.DependencyTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := weaviate.New("http://index.test")
			store.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Location": []string{"http://other.test"}},
					Body:       http.NoBody,
				}, nil
			})
			err := store.Ready(t.Context())
			var got workqueue.Congestion
			if err == nil || errors.As(err, &got) != (tc.want != "") || got != tc.want {
				t.Fatalf("Ready error=%v classified as %q, want an error with classification %q", err, got, tc.want)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
