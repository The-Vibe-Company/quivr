package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// observedWait signals when scoreDocuments has reached its flight select.
type observedWait struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *observedWait) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestConcurrentRerankMisses(t *testing.T) {
	t.Run("default", func(t *testing.T) { testConcurrentRerankMisses(t, false) })
	t.Run("with_pair_cache", func(t *testing.T) { testConcurrentRerankMisses(t, true) })
}

func testConcurrentRerankMisses(t *testing.T, cacheEnabled bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requests := make(chan []string, 4)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		requests <- body.Texts
		select {
		case <-release:
			// Return scores out of order, with a different margin per text.
			if body.Texts[0] == "first" {
				_, _ = w.Write([]byte(`[{"index":1,"score":0.5,"raw_score":0},{"index":0,"score":0.75,"raw_score":3}]`))
			} else {
				_, _ = w.Write([]byte(`[{"index":1,"score":0.75,"raw_score":3},{"index":0,"score":0.5,"raw_score":0}]`))
			}
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	r := retriever{client: server.Client(), cache: &pairCache{}}
	cfg := configuration{RerankEndpoint: server.URL, CacheScores: cacheEnabled, CacheMaxEntries: 10, CacheTTLSeconds: 60}
	type result struct {
		scores rerankScores
		sent   int
		err    error
	}
	start := func(parent context.Context, org string, docs []string) (<-chan result, <-chan struct{}) {
		watcher := &observedWait{Context: parent, waiting: make(chan struct{})}
		out := make(chan result, 1)
		go func() {
			scores, sent, err := r.scoreDocuments(watcher, cfg, org, "query", docs, 1)
			out <- result{scores, sent, err}
		}()
		return out, watcher.waiting
	}
	await := func(c <-chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case <-ctx.Done():
			t.Fatal("rerank caller did not reach its wait")
		}
	}
	receive := func(c <-chan result) result {
		t.Helper()
		select {
		case out := <-c:
			return out
		case <-ctx.Done():
			t.Fatal("rerank caller did not return")
			return result{}
		}
	}
	expectRequest := func(want []string) {
		t.Helper()
		select {
		case got := <-requests:
			if !slices.Equal(got, want) {
				t.Fatalf("sent %q, want %q", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("missing upstream request for %q", want)
		}
	}
	docs := []string{"first", "second"}
	leaderCtx, cancelLeader := context.WithCancel(ctx)
	defer cancelLeader()
	leader, _ := start(leaderCtx, "one", docs)
	expectRequest(docs)
	waiter, waiting := start(ctx, "one", docs)
	await(waiting)
	otherOrg, _ := start(ctx, "two", docs)
	expectRequest(docs)
	extraDocs := []string{"second", "first"}
	otherOrder, _ := start(ctx, "one", extraDocs)
	expectRequest(extraDocs)

	cancelLeader()
	if got := receive(leader); !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled caller returned %+v", got)
	}
	unblock()
	check := func(got result, wantSent int, wantProb, wantRaw []float64) {
		t.Helper()
		if got.err != nil || got.sent != wantSent ||
			!slices.EqualFunc(got.scores.Prob, wantProb, sameFloatBits) ||
			!slices.EqualFunc(got.scores.Raw, wantRaw, sameFloatBits) {
			t.Fatalf("got %+v, want %d sent and unchanged scores", got, wantSent)
		}
	}
	prob, raw := []float64{0.75, 0.5}, []float64{3, 0}
	check(receive(waiter), 0, prob, raw)
	check(receive(otherOrg), 2, prob, raw)
	check(receive(otherOrder), 2, []float64{0.5, 0.75}, []float64{0, 3})
	later, _ := start(ctx, "one", docs)
	wantSent := 0
	if !cacheEnabled {
		expectRequest(docs)
		wantSent = len(docs)
	}
	check(receive(later), wantSent, prob, raw)
	select {
	case got := <-requests:
		t.Fatalf("unexpected duplicate request for %q", got)
	default:
	}
}

func sameFloatBits(a, b float64) bool { return math.Float64bits(a) == math.Float64bits(b) }

func TestRerankFlightPanicReleasesWaitersAndAllowsRetry(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	var flights rerankFlights
	key := rerankFlightKey{timeoutMS: int(time.Minute / time.Millisecond)}
	work := make(chan context.Context, 1)
	release := make(chan struct{})
	leader, _ := flights.join(ctx, key, func(workCtx context.Context) (rerankScores, error) {
		work <- workCtx
		<-release
		panic("upstream panic")
	})
	retry := func(context.Context) (rerankScores, error) { return rerankScores{Prob: []float64{0.75}}, nil }
	waiter, started := flights.join(ctx, key, retry)
	close(release)
	if started {
		t.Fatal("waiter started a second upstream request")
	}
	for _, call := range []*rerankFlight{leader, waiter} {
		if _, err := flights.wait(ctx, key, call); !errors.Is(err, errRerankFlightAborted) {
			t.Fatalf("panicked flight returned %v, want an aborted request", err)
		}
	}
	if workCtx := <-work; !errors.Is(workCtx.Err(), context.Canceled) {
		t.Fatalf("panicked flight left transport active: %v", workCtx.Err())
	}
	if scores, started, err := flights.score(ctx, key, retry); !started || err != nil || !slices.Equal(scores.Prob, []float64{0.75}) {
		t.Fatalf("retry returned %+v, started=%t, err=%v", scores, started, err)
	}
}

func TestAbandonedRerankFlightCancelsUpstreamAndAllowsRetry(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	caller, cancel := context.WithCancel(ctx)
	defer cancel()
	var flights rerankFlights
	const transportTimeout = time.Minute
	key := rerankFlightKey{
		pairKey:   pairKey{organizationID: "one"},
		timeoutMS: int(transportTimeout / time.Millisecond),
	}
	beforeStart := time.Now()
	started := make(chan time.Time, 1)
	canceled := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, _, err := flights.score(caller, key, func(work context.Context) (rerankScores, error) {
			deadline, _ := work.Deadline()
			started <- deadline
			<-work.Done()
			close(canceled)
			return rerankScores{}, work.Err()
		})
		result <- err
	}()
	select {
	case deadline := <-started:
		if deadline.Before(beforeStart.Add(transportTimeout)) || deadline.After(time.Now().Add(transportTimeout)) {
			t.Fatalf("transport deadline %v does not use the configured %v timeout", deadline, transportTimeout)
		}
	case <-ctx.Done():
		t.Fatal("shared request did not start")
	}
	cancel()
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("abandoned request did not cancel its transport")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned caller returned %v, want cancellation", err)
		}
	case <-ctx.Done():
		t.Fatal("abandoned caller did not return")
	}
	if _, started, err := flights.score(ctx, key, func(context.Context) (rerankScores, error) {
		return rerankScores{}, nil
	}); !started || err != nil {
		t.Fatalf("retry joined abandoned request or failed: started=%t, err=%v", started, err)
	}
}
