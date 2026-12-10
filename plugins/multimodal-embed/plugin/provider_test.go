package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type fakeNetTimeoutErr struct{}

func (fakeNetTimeoutErr) Error() string   { return "i/o timeout" }
func (fakeNetTimeoutErr) Timeout() bool   { return true }
func (fakeNetTimeoutErr) Temporary() bool { return true }

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

type canceledBody struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (r canceledBody) Read([]byte) (int, error) {
	r.cancel()
	<-r.ctx.Done()
	return 0, fakeNetTimeoutErr{}
}

// Owns transient transport retries inside provider.send() and the lifted
// batch_size / max_concurrent_requests / request_timeout_ms validation bounds.
func TestProviderRetriesTransientTransportErrorsAndConfigCaps(t *testing.T) {
	t.Run("retries transient client.Do errors up to MaxRetries", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"io.EOF", io.EOF},
			{"io.ErrUnexpectedEOF", io.ErrUnexpectedEOF},
			{"ECONNRESET", syscall.ECONNRESET},
			{"net.Error timeout", fakeNetTimeoutErr{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var attempts atomic.Int32
					c := testConfig("openai", "http://fake.local")
					c.Model = "google/embeddinggemma-2"
					c.MaxRetries = 2
					ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
					ing.provider.client = &http.Client{
						Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
							n := attempts.Add(1)
							if n <= 2 {
								return nil, tc.err
							}
							body := `{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}]}`
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     make(http.Header),
								Body:       io.NopCloser(strings.NewReader(body)),
							}, nil
						}),
					}

					vec, err := ing.EmbedQuery(t.Context(), queryRequest(c, "retry transient"))
					if err != nil {
						t.Fatalf("EmbedQuery failed after transient %s: %v", tc.name, err)
					}
					if len(vec) != c.Dimensions {
						t.Fatalf("vector length = %d, want %d", len(vec), c.Dimensions)
					}
					if got := attempts.Load(); got != 3 {
						t.Fatalf("attempts = %d, want 3 (2 transient failures + 1 success)", got)
					}
				})
			})
		}
	})

	t.Run("does not retry when caller context is cancelled", func(t *testing.T) {
		var attempts atomic.Int32
		c := testConfig("openai", "http://fake.local")
		c.Model = "google/embeddinggemma-2"
		c.MaxRetries = 3
		ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
		ctx, cancel := context.WithCancel(t.Context())
		ing.provider.client = &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				attempts.Add(1)
				cancel()
				return nil, io.EOF
			}),
		}

		if _, err := ing.EmbedQuery(ctx, queryRequest(c, "cancelled")); err == nil {
			t.Fatal("expected error after cancellation")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1 when ctx cancelled", got)
		}
	})

	t.Run("stops after MaxRetries on persistent transport error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			c := testConfig("openai", "http://fake.local")
			c.Model = "google/embeddinggemma-2"
			c.MaxRetries = 2
			ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
			ing.provider.client = &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					attempts.Add(1)
					return nil, io.ErrUnexpectedEOF
				}),
			}

			_, err := ing.EmbedQuery(t.Context(), queryRequest(c, "always eof"))
			if err == nil {
				t.Fatal("expected error after exhausting retries")
			}
			if got := attempts.Load(); got != 3 {
				t.Fatalf("attempts = %d, want 3 (1 initial + 2 retries)", got)
			}
		})
	})

	t.Run("retries transient body read errors on HTTP 200", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			c := testConfig("openai", "http://fake.local")
			c.Model = "google/embeddinggemma-2"
			c.MaxRetries = 2
			ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
			ing.provider.client = &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if attempts.Add(1) == 1 {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(errReader{err: io.ErrUnexpectedEOF}),
						}, nil
					}
					body := `{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}]}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			}
			if _, err := ing.EmbedQuery(t.Context(), queryRequest(c, "body eof")); err != nil {
				t.Fatalf("EmbedQuery failed after transient 200 body EOF: %v", err)
			}
			if got := attempts.Load(); got != 2 {
				t.Fatalf("attempts = %d, want 2", got)
			}
		})
	})

	for _, tc := range []struct {
		name         string
		cancelReader bool
		wantLimit    int
		wantCode     string
	}{
		{"dependency body-read timeout backs off", false, 4, "provider_timeout"},
		{"timeout after caller canceled during body read preserves admission", true, 8, "invalid_provider_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig("openai", "http://fake.local")
			c.MaxConcurrentRequests = 8
			c.MaxRetries = 0
			ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ing.provider.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var body io.Reader = errReader{err: fakeNetTimeoutErr{}}
				if tc.cancelReader {
					body = canceledBody{ctx: req.Context(), cancel: cancel}
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(body),
				}, nil
			})}
			_, err := ing.EmbedQuery(ctx, queryRequest(c, "body stalls"))
			var refusal *quivrplugin.IngestError
			if !errors.As(err, &refusal) || !refusal.Retryable || refusal.Code != tc.wantCode ||
				errors.Is(ctx.Err(), context.Canceled) != tc.cancelReader {
				t.Fatalf("response error=%v caller context=%v, want retryable %s", err, ctx.Err(), tc.wantCode)
			}
			if got := ing.provider.gate.limit; got != tc.wantLimit {
				t.Fatalf("provider admission = %d, want %d", got, tc.wantLimit)
			}
		})
	}

	t.Run("does not retry permanent DNS errors", func(t *testing.T) {
		var attempts atomic.Int32
		c := testConfig("openai", "http://fake.local")
		c.Model = "google/embeddinggemma-2"
		c.MaxRetries = 2
		ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
		ing.provider.client = &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, &net.DNSError{Err: "no such host", Name: "bad.invalid", IsNotFound: true}
			}),
		}
		if _, err := ing.EmbedQuery(t.Context(), queryRequest(c, "nxdomain")); err == nil {
			t.Fatal("expected error on permanent DNS failure")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1 for permanent DNS error", got)
		}
	})

	t.Run("does not retry non-transient client errors", func(t *testing.T) {
		var attempts atomic.Int32
		c := testConfig("openai", "http://fake.local")
		c.Model = "google/embeddinggemma-2"
		c.MaxRetries = 2
		ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
		ing.provider.client = &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				attempts.Add(1)
				return nil, errors.New("unsupported protocol scheme")
			}),
		}

		if _, err := ing.EmbedQuery(t.Context(), queryRequest(c, "non-transient")); err == nil {
			t.Fatal("expected error on non-transient transport failure")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1 for non-transient error", got)
		}
	})

	t.Run("config validation caps lifted with defaults unchanged", func(t *testing.T) {
		def, err := parseConfiguration([]byte(`{"format":"openai","base_url":"http://example.org","auth":"none","model":"google/embeddinggemma-2","dimensions":768}`))
		if err != nil {
			t.Fatalf("default config rejected: %v", err)
		}
		if def.BatchSize != 16 || def.MaxConcurrentRequests != 4 || def.RequestTimeoutMS != 4000 {
			t.Fatalf("defaults changed: batch_size=%d max_concurrent=%d timeout_ms=%d", def.BatchSize, def.MaxConcurrentRequests, def.RequestTimeoutMS)
		}

		atCap, err := parseConfiguration([]byte(`{"format":"openai","base_url":"http://example.org","auth":"none","model":"google/embeddinggemma-2","dimensions":768,"batch_size":128,"max_concurrent_requests":64,"request_timeout_ms":30000}`))
		if err != nil {
			t.Fatalf("config at lifted caps rejected: %v", err)
		}
		if atCap.BatchSize != 128 || atCap.MaxConcurrentRequests != 64 || atCap.RequestTimeoutMS != 30000 {
			t.Fatalf("lifted cap values mismatch: %+v", atCap)
		}

		cohereAtCap, err := parseConfiguration([]byte(`{"format":"cohere","base_url":"http://example.org","auth":"none","model":"cohere-embed","dimensions":768,"batch_size":96}`))
		if err != nil || cohereAtCap.BatchSize != 96 {
			t.Fatalf("cohere batch_size 96 rejected: cfg=%+v err=%v", cohereAtCap, err)
		}

		for _, tc := range []struct{ raw, reason string }{
			{`{"format":"openai","base_url":"http://example.org","auth":"none","model":"google/embeddinggemma-2","dimensions":768,"batch_size":129}`, "invalid segment or batch limits"},
			{`{"format":"cohere","base_url":"http://example.org","auth":"none","model":"cohere-embed","dimensions":768,"batch_size":97}`, "invalid segment or batch limits"},
			{`{"format":"openai","base_url":"http://example.org","auth":"none","model":"google/embeddinggemma-2","dimensions":768,"max_concurrent_requests":65}`, "max_concurrent_requests must be between 1 and 64"},
			{`{"format":"openai","base_url":"http://example.org","auth":"none","model":"google/embeddinggemma-2","dimensions":768,"request_timeout_ms":30001}`, "invalid timeout or retry bounds"},
		} {
			if _, err := parseConfiguration([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("config %s: got %v, want %q", tc.raw, err, tc.reason)
			}
		}
	})
}

// Owns the loopback query transport: tiny JSON bodies are never compressed and
// idle connections stay pooled, so query bursts do not redial the local encoder.
func TestLocalQueryClientPoolsLoopbackConnectionsWithoutCompression(t *testing.T) {
	var newConns, gzipRequests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"status":"ok","model":"test-model","model_revision":"914f7f89142e33e7","source_revision":"914f7f89142e33e77833254d9c9b90c3cef7303b","dimensions":8}`))
			return
		}
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			gzipRequests.Add(1)
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}]}`))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	c := testConfig("openai", "http://127.0.0.1:9")
	c.Revision = "914f7f89142e33e7"
	i := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	if err := i.localQueries(t.Context(), server.URL+"/v1"); err != nil {
		t.Fatal(err)
	}

	transport, ok := i.queries.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("local query transport = %T, want *http.Transport", i.queries.client.Transport)
	}
	if transport.MaxIdleConnsPerHost < 16 || transport.MaxIdleConns < 32 || transport.IdleConnTimeout != 90*time.Second || !transport.DisableCompression || transport.MaxConnsPerHost < transport.MaxIdleConnsPerHost {
		t.Fatalf("local query transport: idle per host %d, idle %d, idle timeout %s, compression disabled %t, max per host %d; want >=16, >=32, 90s, true, >= idle per host",
			transport.MaxIdleConnsPerHost, transport.MaxIdleConns, transport.IdleConnTimeout, transport.DisableCompression, transport.MaxConnsPerHost)
	}

	// The readiness probe has its own client; count connections from here on.
	before := newConns.Load()
	for range 5 {
		if _, err := i.EmbedQuery(t.Context(), queryRequest(c, "renewable energy")); err != nil {
			t.Fatal(err)
		}
	}
	if got := newConns.Load() - before; got != 1 {
		t.Fatalf("5 sequential local queries opened %d connections, want 1 reused connection", got)
	}
	if got := gzipRequests.Load(); got != 0 {
		t.Fatalf("%d local query requests advertised gzip, want none", got)
	}

	// Remote providers keep default compression: only the loopback path opts out.
	if remote, ok := newProviderHTTPClient(time.Second, 4).Transport.(*http.Transport); !ok || remote.DisableCompression || remote.ReadBufferSize != 64<<10 || remote.WriteBufferSize != 64<<10 {
		t.Fatalf("remote provider transport mismatch: %T", remote)
	}
}

// Owns response buffer pooling, cap bounds, slab 3-index isolation, and
// concurrent reuse safety under -race.
func TestResponseBufferPoolAndSlabDecode(t *testing.T) {
	t.Run("cap bounds and pool retention", func(t *testing.T) {
		pool := make(chan *[]byte, 2)
		// Chunked (ContentLength == -1) within maxPooledResponseBytes is pooled.
		chunkedPayload := bytes.Repeat([]byte("a"), 64<<10)
		bp := acquireResponseBuf(pool, -1, initialResponseBufCap)
		got, err := readResponseBody(bytes.NewReader(chunkedPayload), bp, maxResponseBodyBytes+1)
		if err != nil || len(got) != len(chunkedPayload) {
			t.Fatalf("chunked read: len=%d err=%v", len(got), err)
		}
		releaseResponseBuf(pool, bp)
		if len(pool) != 1 {
			t.Fatalf("expected chunked buffer <= 2 MiB to be pooled, pool len=%d", len(pool))
		}

		// Oversized buffer (> maxPooledResponseBytes) must not be retained in pool.
		oversized := make([]byte, maxPooledResponseBytes+1024)
		bigBP := acquireResponseBuf(pool, int64(len(oversized)), initialResponseBufCap)
		if gotBig, err := readResponseBody(bytes.NewReader(oversized), bigBP, maxResponseBodyBytes+1); err != nil || len(gotBig) != len(oversized) {
			t.Fatalf("oversized read: len=%d err=%v", len(gotBig), err)
		}
		releaseResponseBuf(pool, bigBP)
		if len(pool) != 0 {
			t.Fatalf("expected > 2 MiB buffer to be dropped, pool len=%d", len(pool))
		}

		// Exact maxResponseBodyBytes accepted; +1 exceeds limit and triggers invalid_provider_response.
		for _, tc := range []struct {
			name    string
			size    int
			wantErr bool
		}{
			{"exact_16MiB", maxResponseBodyBytes, false},
			{"over_16MiB", maxResponseBodyBytes + 1, true},
		} {
			prefix := `{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}],"pad":"`
			suffix := `"}`
			pad := tc.size - len(prefix) - len(suffix)
			body := make([]byte, 0, tc.size)
			body = append(body, prefix...)
			body = append(body, bytes.Repeat([]byte("x"), pad)...)
			body = append(body, suffix...)
			c := testConfig("openai", "http://fake.local")
			c.MaxRetries = 0
			ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
			ing.provider.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(body)),
					Header:        make(http.Header),
					Body:          io.NopCloser(bytes.NewReader(body)),
				}, nil
			})}
			cost := 8
			vecs, err := ing.provider.requestWithCost(t.Context(), []string{"x"}, "document", []string{"inv"}, false, &cost)
			if tc.wantErr {
				var ie *quivrplugin.IngestError
				if !errors.As(err, &ie) || ie.Code != "invalid_provider_response" {
					t.Fatalf("%s: err=%v, want invalid_provider_response", tc.name, err)
				}
			} else if err != nil || len(vecs) != 1 || len(vecs[0]) != 8 {
				t.Fatalf("%s: vecs=%d err=%v, want 1 vector", tc.name, len(vecs), err)
			}
		}
	})

	t.Run("concurrent reuse and slab isolation", func(t *testing.T) {
		const dims = 64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Input) != 2 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			id, err := strconv.Atoi(req.Input[0])
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if id%5 == 0 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"context_length_exceeded"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if id%2 == 1 {
				// Base64 response with known Content-Length.
				v0, v1 := make([]float32, dims), make([]float32, dims)
				for j := range dims {
					v0[j] = float32(id) + float32(j)*0.01
					v1[j] = float32(id+1000) + float32(j)*0.01
				}
				_, _ = fmt.Fprintf(w, `{"data":[{"index":1,"embedding":"%s"},{"index":0,"embedding":"%s"}],"usage":{"prompt_tokens":%d}}`, base64Vector(v1), base64Vector(v0), id)
				return
			}
			// Chunked float JSON response (ContentLength == -1 via Flush).
			flusher, _ := w.(http.Flusher)
			var b bytes.Buffer
			b.WriteString(`{"data":[`)
			for item := range 2 {
				if item > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `{"index":%d,"embedding":[`, item)
				base := float32(id + item*1000)
				for j := range dims {
					if j > 0 {
						b.WriteByte(',')
					}
					b.WriteString(strconv.FormatFloat(float64(base+float32(j)*0.01), 'g', -1, 32))
				}
				b.WriteString(`]}`)
			}
			fmt.Fprintf(&b, `],"usage":{"prompt_tokens":%d}}`, id)
			raw := b.Bytes()
			mid := len(raw) / 2
			_, _ = w.Write(raw[:mid])
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write(raw[mid:])
		}))
		defer srv.Close()

		c := testConfig("openai", srv.URL)
		c.Dimensions = dims
		c.EncodingFormat = "base64"
		c.MaxRetries = 0
		ing := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))

		var wg sync.WaitGroup
		for g := range 16 {
			wg.Go(func() {
				for n := range 15 {
					id := g*100 + n + 1
					cost := 16
					vecs, err := ing.provider.requestWithCost(t.Context(), []string{strconv.Itoa(id), "second"}, "document", []string{"inv"}, false, &cost)
					if id%5 == 0 {
						var refusal *inputRefusal
						if !errors.As(err, &refusal) {
							t.Errorf("id=%d: err=%v, want *inputRefusal", id, err)
						}
						continue
					}
					if err != nil {
						t.Errorf("id=%d: unexpected error: %v", id, err)
						return
					}
					if len(vecs) != 2 || len(vecs[0]) != dims || len(vecs[1]) != dims {
						t.Errorf("id=%d: unexpected shape %d", id, len(vecs))
						return
					}
					if cap(vecs[0]) != dims || cap(vecs[1]) != dims {
						t.Errorf("id=%d: slab slices must cap at dims (%d, %d)", id, cap(vecs[0]), cap(vecs[1]))
						return
					}
					for item := range 2 {
						base := float32(id + item*1000)
						for j := range dims {
							want := base + float32(j)*0.01
							if vecs[item][j] != want {
								t.Errorf("id=%d vec[%d][%d] = %v, want %v", id, item, j, vecs[item][j], want)
								return
							}
						}
					}
					// Appending to vecs[0] must not overwrite vecs[1] in the shared slab.
					orig := vecs[1][0]
					_ = append(vecs[0], -1)
					if vecs[1][0] != orig {
						t.Errorf("id=%d: append to vecs[0] mutated vecs[1][0]", id)
						return
					}
				}
			})
		}
		wg.Wait()
	})
}
