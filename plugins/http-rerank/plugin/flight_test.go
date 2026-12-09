package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// blockingReranker records every upstream batch and holds each response until
// released. Scores are the document length plus the batch number, so callers
// can tell which upstream request produced their scores.
type blockingReranker struct {
	server   *httptest.Server
	batches  chan []string
	release  chan struct{}
	canceled chan struct{}
	mu       sync.Mutex
	count    int
}

func newBlockingReranker(t *testing.T) *blockingReranker {
	t.Helper()
	b := &blockingReranker{
		batches:  make(chan []string, 16),
		release:  make(chan struct{}),
		canceled: make(chan struct{}, 16),
	}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Texts []string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		b.count++
		batch := b.count
		b.mu.Unlock()
		b.batches <- body.Texts
		select {
		case <-b.release:
		case <-r.Context().Done():
			b.canceled <- struct{}{}
			return
		}
		output := make([]map[string]any, len(body.Texts))
		for i, doc := range body.Texts {
			output[i] = map[string]any{"index": i, "score": float64(len(doc) + 100*batch)}
		}
		_ = json.NewEncoder(w).Encode(output)
	}))
	t.Cleanup(func() {
		b.server.Close()
	})
	return b
}

func (b *blockingReranker) requests() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.count
}

func (b *blockingReranker) nextBatch(t *testing.T) []string {
	t.Helper()
	select {
	case got := <-b.batches:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("no upstream batch arrived")
		return nil
	}
}

func flightConfig(endpoint string) configuration {
	return configuration{
		Endpoint: endpoint, Protocol: "tei", CacheScores: true, TimeoutMS: 5000, MaxDocChars: 4000,
	}
}

func testRetriever() retriever {
	return retriever{client: http.DefaultClient, stats: &diagnostics{}, cache: &pairCache{capacity: 64}, flights: &pairFlights{}}
}

// waitForWaiters blocks until the batch scoring key has want waiters.
func waitForWaiters(t *testing.T, r retriever, key pairKey, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.flights.mu.Lock()
		flight, ok := r.flights.active[key]
		got := 0
		if ok {
			got = flight.batch.waiters
		}
		r.flights.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("flight never reached %d waiters", want)
}

func flightKey(cfg configuration, organizationID, query, doc string) pairKey {
	return pairKey{
		organizationID: organizationID,
		endpoint:       cfg.Endpoint, protocol: cfg.Protocol, model: cfg.Model,
		query: sha256.Sum256([]byte(query)), doc: sha256.Sum256([]byte(doc)),
	}
}

type scoreResult struct {
	scores []float64
	phase  string
	err    error
}

func scoreAsync(ctx context.Context, r retriever, cfg configuration, org, query string, docs ...string) <-chan scoreResult {
	out := make(chan scoreResult, 1)
	go func() {
		scores, phase, err := r.scoreDocuments(ctx, cfg, org, query, docs)
		out <- scoreResult{scores, phase, err}
	}()
	return out
}

func receive(t *testing.T, results <-chan scoreResult) scoreResult {
	t.Helper()
	select {
	case got := <-results:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("scoreDocuments did not return")
		return scoreResult{}
	}
}

func TestPairFlightsCoalesceConcurrentMisses(t *testing.T) {
	up := newBlockingReranker(t)
	r := testRetriever()
	cfg := flightConfig(up.server.URL)

	first := scoreAsync(t.Context(), r, cfg, "org-a", "query", "aa", "bbbb")
	if got := up.nextBatch(t); !reflect.DeepEqual(got, []string{"aa", "bbbb"}) {
		t.Fatalf("first batch = %q", got)
	}
	second := scoreAsync(t.Context(), r, cfg, "org-a", "query", "bbbb", "aa", "aa")
	waitForWaiters(t, r, flightKey(cfg, "org-a", "query", "aa"), 2)
	// A partially overlapping caller sends only the pair nobody is scoring.
	third := scoreAsync(t.Context(), r, cfg, "org-a", "query", "cccccc", "aa")
	if got := up.nextBatch(t); !reflect.DeepEqual(got, []string{"cccccc"}) {
		t.Fatalf("overlapping caller sent %q, want only the new pair", got)
	}
	waitForWaiters(t, r, flightKey(cfg, "org-a", "query", "aa"), 3)
	close(up.release)

	for name, test := range map[string]struct {
		results <-chan scoreResult
		want    []float64
	}{
		"first":  {first, []float64{102, 104}},
		"second": {second, []float64{104, 102, 102}},
		"third":  {third, []float64{206, 102}},
	} {
		got := receive(t, test.results)
		if got.err != nil || !reflect.DeepEqual(got.scores, test.want) {
			t.Errorf("%s caller = %v, %v; want %v", name, got.scores, got.err, test.want)
		}
	}
	if n := up.requests(); n != 2 {
		t.Fatalf("upstream requests = %d, want 2", n)
	}
	r.flights.mu.Lock()
	defer r.flights.mu.Unlock()
	if len(r.flights.active) != 0 {
		t.Fatalf("finished flights still published: %d", len(r.flights.active))
	}
}

func TestPairFlightsNeverShareAcrossOrganizations(t *testing.T) {
	up := newBlockingReranker(t)
	r := testRetriever()
	cfg := flightConfig(up.server.URL)

	orgA := scoreAsync(t.Context(), r, cfg, "org-a", "query", "same passage")
	up.nextBatch(t)
	orgB := scoreAsync(t.Context(), r, cfg, "org-b", "query", "same passage")
	// org-b must send its own request even though org-a is scoring the
	// identical endpoint, model, query and passage right now.
	if got := up.nextBatch(t); !reflect.DeepEqual(got, []string{"same passage"}) {
		t.Fatalf("org-b batch = %q", got)
	}
	r.flights.mu.Lock()
	a, b := r.flights.active[flightKey(cfg, "org-a", "query", "same passage")], r.flights.active[flightKey(cfg, "org-b", "query", "same passage")]
	r.flights.mu.Unlock()
	if a.batch == nil || b.batch == nil || a.batch == b.batch || a.batch.waiters != 1 || b.batch.waiters != 1 {
		t.Fatalf("organizations share a flight: %+v %+v", a, b)
	}
	close(up.release)
	gotA, gotB := receive(t, orgA), receive(t, orgB)
	if gotA.err != nil || gotB.err != nil || gotA.scores[0] == gotB.scores[0] {
		t.Fatalf("org-a %v/%v and org-b %v/%v; want independent scores", gotA.scores, gotA.err, gotB.scores, gotB.err)
	}
	// Cached scores stay scoped too.
	again, _, err := r.scoreDocuments(t.Context(), cfg, "org-b", "query", []string{"same passage"})
	if err != nil || again[0] != gotB.scores[0] {
		t.Fatalf("org-b cached score = %v, %v; want %v", again, err, gotB.scores)
	}
}

func TestPairFlightsSurviveStartingCallerCancellation(t *testing.T) {
	up := newBlockingReranker(t)
	r := testRetriever()
	cfg := flightConfig(up.server.URL)

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	leader := scoreAsync(leaderCtx, r, cfg, "org-a", "query", "doc")
	up.nextBatch(t)
	sibling := scoreAsync(t.Context(), r, cfg, "org-a", "query", "doc")
	waitForWaiters(t, r, flightKey(cfg, "org-a", "query", "doc"), 2)

	cancelLeader()
	got := receive(t, leader)
	if got.err == nil || got.err.Error() != "reranker request was canceled" || got.phase != timeoutPhaseNone {
		t.Fatalf("canceled leader = %v, %q, %v", got.scores, got.phase, got.err)
	}
	waitForWaiters(t, r, flightKey(cfg, "org-a", "query", "doc"), 1)
	close(up.release)
	got = receive(t, sibling)
	if got.err != nil || !reflect.DeepEqual(got.scores, []float64{103}) {
		t.Fatalf("sibling after leader cancellation = %v, %v; want [103]", got.scores, got.err)
	}
	select {
	case <-up.canceled:
		t.Fatal("leader cancellation aborted the shared upstream request")
	default:
	}
	if score, ok := r.cache.get(flightKey(cfg, "org-a", "query", "doc")); !ok || score != 103 {
		t.Fatalf("shared result was not cached: %v, %v", score, ok)
	}
	if n := up.requests(); n != 1 {
		t.Fatalf("upstream requests = %d, want 1", n)
	}
}

func TestPairFlightsCancelWhenEveryCallerLeaves(t *testing.T) {
	up := newBlockingReranker(t)
	r := testRetriever()
	cfg := flightConfig(up.server.URL)

	ctx, cancel := context.WithCancel(t.Context())
	first := scoreAsync(ctx, r, cfg, "org-a", "query", "doc")
	up.nextBatch(t)
	second := scoreAsync(ctx, r, cfg, "org-a", "query", "doc")
	waitForWaiters(t, r, flightKey(cfg, "org-a", "query", "doc"), 2)
	cancel()
	for _, results := range []<-chan scoreResult{first, second} {
		if got := receive(t, results); got.err == nil {
			t.Fatalf("canceled caller returned %v", got.scores)
		}
	}
	select {
	case <-up.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned upstream request was not canceled")
	}
	r.flights.mu.Lock()
	active := len(r.flights.active)
	r.flights.mu.Unlock()
	if active != 0 {
		t.Fatalf("abandoned flight still published: %d", active)
	}
	if _, ok := r.cache.get(flightKey(cfg, "org-a", "query", "doc")); ok {
		t.Fatal("aborted request cached a score")
	}

	// A later caller starts a fresh request instead of joining the aborted one.
	close(up.release)
	got, _, err := r.scoreDocuments(t.Context(), cfg, "org-a", "query", []string{"doc"})
	if err != nil || len(got) != 1 || got[0] != 203 {
		t.Fatalf("fresh request after abort = %v, %v; want [203]", got, err)
	}
}

func TestPairFlightsWaiterDeadlineReportsSharedPhase(t *testing.T) {
	up := newBlockingReranker(t)
	r := testRetriever()
	cfg := flightConfig(up.server.URL)

	leader := scoreAsync(t.Context(), r, cfg, "org-a", "query", "doc")
	up.nextBatch(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	got := receive(t, scoreAsync(ctx, r, cfg, "org-a", "query", "doc"))
	if got.err == nil || got.phase != timeoutPhaseHTTPRoundTrip || !strings.Contains(got.err.Error(), timeoutPhaseHTTPRoundTrip) {
		t.Fatalf("waiter deadline = %q, %v; want %s timeout", got.phase, got.err, timeoutPhaseHTTPRoundTrip)
	}
	close(up.release)
	if got := receive(t, leader); got.err != nil {
		t.Fatalf("leader failed after waiter deadline: %v", got.err)
	}
}

func TestPairFlightsShareUpstreamFailure(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	r := testRetriever()
	cfg := flightConfig(server.URL)
	first := scoreAsync(t.Context(), r, cfg, "org-a", "query", "doc")
	<-arrived
	second := scoreAsync(t.Context(), r, cfg, "org-a", "query", "doc")
	waitForWaiters(t, r, flightKey(cfg, "org-a", "query", "doc"), 2)
	close(release)
	for _, results := range []<-chan scoreResult{first, second} {
		if got := receive(t, results); got.err == nil || got.err.Error() != "reranker returned HTTP 503" {
			t.Fatalf("caller = %v, %v; want the shared HTTP failure", got.scores, got.err)
		}
	}
	if _, ok := r.cache.get(flightKey(cfg, "org-a", "query", "doc")); ok {
		t.Fatal("failed request cached a score")
	}
}

func TestPairCacheBatchedMatchesSingleOperations(t *testing.T) {
	keys := make([]pairKey, 12)
	for i := range keys {
		keys[i] = pairKey{doc: [32]byte{byte(i)}}
	}
	single, batched := pairCache{capacity: 5}, pairCache{capacity: 5}
	writes := []int{0, 1, 2, 1, 3, 4, 5, 0, 6, 7, 2, 8}
	scores := make([]float64, len(writes))
	writeKeys := make([]pairKey, len(writes))
	for i, k := range writes {
		scores[i] = float64(10*i + k)
		writeKeys[i] = keys[k]
		single.put(keys[k], scores[i])
	}
	batched.putMany(writeKeys, scores)
	singleScores, batchedScores := make([]float64, len(keys)), make([]float64, len(keys))
	singleFound := make([]bool, len(keys))
	for i, key := range keys {
		singleScores[i], singleFound[i] = single.get(key)
	}
	batchedFound := batched.getMany(keys, batchedScores)
	if !reflect.DeepEqual(singleFound, batchedFound) || !reflect.DeepEqual(singleScores, batchedScores) {
		t.Fatalf("batched cache = %v %v, single = %v %v", batchedFound, batchedScores, singleFound, singleScores)
	}
	order := func(c *pairCache) []pairKey {
		var out []pairKey
		for e := c.recent.Front(); e != nil; e = e.Next() {
			out = append(out, e.Value.(pairScore).key)
		}
		return out
	}
	if !reflect.DeepEqual(order(&single), order(&batched)) {
		t.Fatal("batched cache diverged from single-operation LRU order")
	}
}

// legacyTruncate is formatDocument's truncation before the byte-length fast path.
func legacyTruncate(text string, limit int) string {
	count := 0
	for offset := range text {
		if count == limit {
			return text[:offset]
		}
		count++
	}
	return text
}

func TestFormatDocumentTruncationParity(t *testing.T) {
	texts := []string{
		"", "a", "plain ascii text", strings.Repeat("é", 210), "naïve café 🙂 日本語 text",
		strings.Repeat("🙂", 7) + "tail", "ab\xffcd\xfe", "日本" + strings.Repeat("x", 20),
	}
	for _, text := range texts {
		for _, limit := range []int{-1, 0, 1, 2, 3, 4, 5, 7, 8, 10, 16, 21, 200, 210, 211, 419, 420, 421, 4000} {
			c := quivrplugin.Candidate{Text: text}
			got, _ := formatDocument(c, configuration{MaxDocChars: limit})
			if want := legacyTruncate(text, limit); got != want {
				t.Fatalf("formatDocument(%q, %d) = %q, want %q", text, limit, got, want)
			}
			if utf8.ValidString(text) && !utf8.ValidString(got) {
				t.Fatalf("formatDocument(%q, %d) split a rune: %q", text, limit, got)
			}
		}
	}
}

func BenchmarkScoreDocumentsCacheHit(b *testing.B) {
	r := testRetriever()
	r.cache = &pairCache{capacity: 4096}
	cfg := flightConfig("http://127.0.0.1:1/rerank")
	docs := make([]string, profileLimit)
	for i := range docs {
		docs[i] = fmt.Sprintf("passage %d %s", i, strings.Repeat("body ", 40))
	}
	for i, doc := range docs {
		r.cache.put(flightKey(cfg, "org-a", "query", doc), float64(i))
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, _, err := r.scoreDocuments(context.Background(), cfg, "org-a", "query", docs); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkFormatDocument(b *testing.B) {
	cfg := configuration{MaxDocChars: 4000, IncludeTitle: true}
	for _, test := range []struct {
		name string
		text string
	}{
		{"short_ascii", strings.Repeat("word ", 300)},
		{"short_utf8", strings.Repeat("é", 1500)},
		{"long_ascii", strings.Repeat("word ", 2000)},
	} {
		c := quivrplugin.Candidate{Text: test.text}
		b.Run(test.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				formatDocument(c, cfg)
			}
		})
	}
}
