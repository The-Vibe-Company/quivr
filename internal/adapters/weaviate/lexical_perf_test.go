package weaviate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

var lexicalSegmentFilter = regexp.MustCompile(`path:\["segmentId"\],operator:(ContainsAny|Equal),valueText:(\[[^]]*\]|"[^"]*")`)

// lexicalLatencyHTTP is a race-safe Weaviate fake that delays every
// GraphQL/PATCH request and records the peak number of concurrent requests.
type lexicalLatencyHTTP struct {
	latency time.Duration
	// truncate pads every multi-segment ContainsAny inventory to the
	// inventory limit so UpdateLexicalText takes the per-segment probe path.
	truncate bool
	// block, when set, parks every request until its context is cancelled.
	block bool
	// panicProbe panics on the per-segment probe for this segment.
	panicProbe string
	// patch404 answers 404 to a PATCH of this object ID.
	patch404 string

	inFlight    atomic.Int64
	maxInFlight atomic.Int64
	started     atomic.Int64

	mu          sync.Mutex
	rows        map[string][]projectionRowFixture // segmentID -> stored objects
	patched     map[string]string                 // objectID -> lexicalText
	probes      int
	inventories int
}

type projectionRowFixture struct {
	id      string
	lexical string
}

func newLexicalLatencyHTTP(segments, objectsPerSegment int, converged func(seg int) bool) *lexicalLatencyHTTP {
	h := &lexicalLatencyHTTP{rows: map[string][]projectionRowFixture{}, patched: map[string]string{}}
	for i := range segments {
		seg := fmt.Sprintf("seg-%03d", i)
		lex := "old"
		if converged != nil && converged(i) {
			lex = lexicalWant(seg)
		}
		for j := range objectsPerSegment {
			h.rows[seg] = append(h.rows[seg], projectionRowFixture{id: fmt.Sprintf("obj-%03d-%d", i, j), lexical: lex})
		}
	}
	return h
}

func lexicalWant(seg string) string { return "lexical " + seg }

func lexicalUpdates(segments int) []content.SegmentLexicalUpdate {
	out := make([]content.SegmentLexicalUpdate, segments)
	for i := range out {
		seg := fmt.Sprintf("seg-%03d", i)
		out[i] = content.SegmentLexicalUpdate{SegmentID: seg, LexicalText: lexicalWant(seg)}
	}
	return out
}

func (h *lexicalLatencyHTTP) reply(status int, value any) (*http.Response, error) {
	raw, _ := json.Marshal(value)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
}

func (h *lexicalLatencyHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/schema/") {
		return h.reply(http.StatusOK, map[string]any{"properties": []any{map[string]any{"name": lexicalProperty}}})
	}
	n := h.inFlight.Add(1)
	defer h.inFlight.Add(-1)
	for {
		peak := h.maxInFlight.Load()
		if n <= peak || h.maxInFlight.CompareAndSwap(peak, n) {
			break
		}
	}
	h.started.Add(1)
	if h.block {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	select {
	case <-time.After(h.latency):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/graphql":
		return h.graphQL(r)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/objects/"):
		var body struct {
			Properties map[string]string `json:"properties"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		parts := strings.Split(r.URL.Path, "/")
		id := parts[len(parts)-1]
		if id == h.patch404 {
			return h.reply(http.StatusNotFound, nil)
		}
		h.mu.Lock()
		h.patched[id] = body.Properties[lexicalProperty]
		h.mu.Unlock()
		return h.reply(http.StatusNoContent, nil)
	}
	return h.reply(http.StatusNotFound, nil)
}

func (h *lexicalLatencyHTTP) graphQL(r *http.Request) (*http.Response, error) {
	var req struct {
		Query string `json:"query"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, err
	}
	m := lexicalSegmentFilter.FindStringSubmatch(req.Query)
	if m == nil {
		return nil, fmt.Errorf("unexpected lexical query %q", req.Query)
	}
	var segments []string
	if m[1] == "Equal" {
		var seg string
		if err := json.Unmarshal([]byte(m[2]), &seg); err != nil {
			return nil, err
		}
		segments = []string{seg}
		if seg == h.panicProbe {
			panic("lexical probe fixture panic")
		}
	} else if err := json.Unmarshal([]byte(m[2]), &segments); err != nil {
		return nil, err
	}
	h.mu.Lock()
	if m[1] == "Equal" {
		h.probes++
	} else {
		h.inventories++
	}
	rows := []map[string]any{}
	for _, seg := range segments {
		for _, obj := range h.rows[seg] {
			lex := obj.lexical
			if p, ok := h.patched[obj.id]; ok {
				lex = p
			}
			rows = append(rows, map[string]any{"segmentId": seg, lexicalProperty: lex, "_additional": map[string]any{"id": obj.id}})
		}
	}
	h.mu.Unlock()
	if h.truncate && m[1] == "ContainsAny" && len(rows) > 0 {
		for i := 0; len(rows) < embeddingInventoryLimit; i++ {
			rows = append(rows, rows[i])
		}
	}
	return h.reply(http.StatusOK, map[string]any{"data": map[string]any{"Get": map[string]any{"LexicalPerf": rows}}})
}

func lexicalPerfStore(h *lexicalLatencyHTTP) (*Store, content.Generation) {
	store := New("https://weaviate.test")
	store.Client.Transport = h
	return store, content.Generation{ID: "gen-1", Collection: "LexicalPerf", SpaceID: "space@1", SpacesProjected: true}
}

// Truncated inventories fall back to per-segment probes; those probes and the
// follow-up PATCH calls must overlap instead of running one at a time, skip
// already-converged objects, and never exceed lexicalPatchConcurrency.
func TestUpdateLexicalTextTruncatedProbesRunConcurrently(t *testing.T) {
	const latency = 30 * time.Millisecond
	segments := lexicalProjectionBatch
	h := newLexicalLatencyHTTP(segments, 1, func(i int) bool { return i%5 == 0 })
	h.latency = latency
	h.truncate = true
	store, g := lexicalPerfStore(h)

	began := time.Now()
	if err := store.UpdateLexicalText(context.Background(), g, "org-1", "corpus-1", lexicalUpdates(segments)); err != nil {
		t.Fatalf("UpdateLexicalText: %v", err)
	}
	elapsed := time.Since(began)

	h.mu.Lock()
	probes, patched := h.probes, len(h.patched)
	h.mu.Unlock()
	if probes != segments {
		t.Fatalf("probes = %d, want %d", probes, segments)
	}
	if want := segments - segments/5; patched != want {
		t.Fatalf("patched = %d, want %d (converged objects must be skipped)", patched, want)
	}
	if peak := h.maxInFlight.Load(); peak < 2 || peak > lexicalPatchConcurrency {
		t.Fatalf("peak in-flight = %d, want within [2, %d]", peak, lexicalPatchConcurrency)
	}
	// One request at a time would take (1 inventory + probes + patches) * latency.
	sequential := time.Duration(1+probes+patched) * latency
	if elapsed >= sequential/2 {
		t.Fatalf("elapsed %v, want < %v (half of sequential %v)", elapsed, sequential/2, sequential)
	}
	t.Logf("elapsed %v vs sequential lower bound %v (peak in-flight %d)", elapsed, sequential, h.maxInFlight.Load())
}

// Concurrent chunk waves share one request budget: even with several waves
// probing and patching at once, in-flight Weaviate requests stay bounded.
func TestUpdateLexicalTextWavesShareBoundedBudget(t *testing.T) {
	for _, truncate := range []bool{false, true} {
		t.Run(fmt.Sprintf("truncate=%v", truncate), func(t *testing.T) {
			segments := lexicalProjectionBatch * (lexicalWaveConcurrency + 2)
			h := newLexicalLatencyHTTP(segments, 2, nil)
			h.latency = 5 * time.Millisecond
			h.truncate = truncate
			store, g := lexicalPerfStore(h)
			if err := store.UpdateLexicalText(context.Background(), g, "org-1", "corpus-1", lexicalUpdates(segments)); err != nil {
				t.Fatalf("UpdateLexicalText: %v", err)
			}
			h.mu.Lock()
			patched, inventories := len(h.patched), h.inventories
			for id, lex := range h.patched {
				seg := "seg-" + strings.Split(id, "-")[1]
				if lex != lexicalWant(seg) {
					t.Errorf("object %s lexicalText = %q, want %q", id, lex, lexicalWant(seg))
				}
			}
			h.mu.Unlock()
			if patched != 2*segments {
				t.Fatalf("patched = %d, want %d", patched, 2*segments)
			}
			if want := segments / lexicalProjectionBatch; inventories != want {
				t.Fatalf("inventories = %d, want %d", inventories, want)
			}
			if peak := h.maxInFlight.Load(); peak > lexicalPatchConcurrency || peak < 2 {
				t.Fatalf("peak in-flight = %d, want within [2, %d]", peak, lexicalPatchConcurrency)
			}
			if h.inFlight.Load() != 0 {
				t.Fatalf("requests still in flight after return: %d", h.inFlight.Load())
			}
		})
	}
}

// A segment absent from its per-segment probe reports ErrProjectionMissing
// before any PATCH of its chunk, and a 404 PATCH in any wave propagates
// ErrProjectionMissing.
func TestUpdateLexicalTextConcurrentProjectionMissing(t *testing.T) {
	t.Run("absent segment on truncated probe", func(t *testing.T) {
		h := newLexicalLatencyHTTP(lexicalProjectionBatch, 1, nil)
		h.latency = time.Millisecond
		h.truncate = true
		store, g := lexicalPerfStore(h)
		updates := lexicalUpdates(lexicalProjectionBatch)
		updates[7].SegmentID = "seg-absent"
		err := store.UpdateLexicalText(context.Background(), g, "org-1", "corpus-1", updates)
		if !errors.Is(err, retrieval.ErrProjectionMissing) {
			t.Fatalf("err = %v, want ErrProjectionMissing", err)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.patched) != 0 {
			t.Fatalf("patched %d objects in a chunk with a missing segment", len(h.patched))
		}
	})
	t.Run("absent segment on inventory", func(t *testing.T) {
		h := newLexicalLatencyHTTP(3*lexicalProjectionBatch, 1, nil)
		h.latency = time.Millisecond
		store, g := lexicalPerfStore(h)
		updates := lexicalUpdates(3 * lexicalProjectionBatch)
		updates[len(updates)-1].SegmentID = "seg-absent"
		err := store.UpdateLexicalText(context.Background(), g, "org-1", "corpus-1", updates)
		if !errors.Is(err, retrieval.ErrProjectionMissing) {
			t.Fatalf("err = %v, want ErrProjectionMissing", err)
		}
	})
	t.Run("404 patch in a later wave", func(t *testing.T) {
		segments := 3 * lexicalProjectionBatch
		h := newLexicalLatencyHTTP(segments, 1, nil)
		h.latency = time.Millisecond
		h.patch404 = fmt.Sprintf("obj-%03d-0", segments-1)
		store, g := lexicalPerfStore(h)
		err := store.UpdateLexicalText(context.Background(), g, "org-1", "corpus-1", lexicalUpdates(segments))
		if !errors.Is(err, retrieval.ErrProjectionMissing) {
			t.Fatalf("err = %v, want ErrProjectionMissing", err)
		}
	})
}

// Cancelling the caller's context unblocks every in-flight probe and wave,
// returns context.Canceled, and leaves no request running after return.
func TestUpdateLexicalTextCancellation(t *testing.T) {
	h := newLexicalLatencyHTTP(4*lexicalProjectionBatch, 1, nil)
	h.block = true
	store, g := lexicalPerfStore(h)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- store.UpdateLexicalText(ctx, g, "org-1", "corpus-1", lexicalUpdates(4*lexicalProjectionBatch))
	}()

	deadline := time.Now().Add(5 * time.Second)
	for h.inFlight.Load() < int64(lexicalWaveConcurrency) {
		if time.Now().After(deadline) {
			t.Fatalf("waves never started: in-flight %d", h.inFlight.Load())
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("UpdateLexicalText did not return after cancellation")
	}
	if n := h.inFlight.Load(); n != 0 {
		t.Fatalf("requests still in flight after return: %d", n)
	}
	if peak := h.maxInFlight.Load(); peak > lexicalPatchConcurrency {
		t.Fatalf("peak in-flight = %d, want <= %d", peak, lexicalPatchConcurrency)
	}
	// A context that is already cancelled issues no Weaviate request.
	before := h.started.Load()
	if err := store.UpdateLexicalText(ctx, g, "org-1", "corpus-1", lexicalUpdates(2*lexicalProjectionBatch)); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled err = %v, want context.Canceled", err)
	}
	if after := h.started.Load(); after != before {
		t.Fatalf("pre-cancelled call issued %d requests", after-before)
	}
}

// lexicalAliasRegressionTransport lets the first PATCH body finish reading
// only after a second UpdateLexicalText call has built its own PATCH body.
type lexicalAliasRegressionTransport struct {
	collection   string
	cancel       context.CancelFunc
	firstDone    chan []byte
	releaseFirst chan struct{}
	releaseOnce  sync.Once
	mu           sync.Mutex
	patches      int
}

func (h *lexicalAliasRegressionTransport) release() {
	h.releaseOnce.Do(func() { close(h.releaseFirst) })
}

func (h *lexicalAliasRegressionTransport) reply(status int, value any) (*http.Response, error) {
	raw, _ := json.Marshal(value)
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header)}, nil
}

func (h *lexicalAliasRegressionTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/schema/"):
		return h.reply(http.StatusOK, map[string]any{"properties": []any{map[string]any{"name": lexicalProperty}}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/graphql":
		rows := []any{map[string]any{"segmentId": "seg-1", lexicalProperty: "old", "_additional": map[string]any{"id": "obj-1"}}}
		return h.reply(http.StatusOK, map[string]any{"data": map[string]any{"Get": map[string]any{h.collection: rows}}})
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/objects/"):
		h.mu.Lock()
		h.patches++
		patch := h.patches
		h.mu.Unlock()
		if patch == 1 {
			body := r.Body
			started := make(chan struct{})
			go func() {
				first := make([]byte, 0, 1)
				one := make([]byte, 1)
				n, _ := body.Read(one)
				first = append(first, one[:n]...)
				close(started)
				<-h.releaseFirst
				rest, _ := io.ReadAll(body)
				h.firstDone <- append(first, rest...)
			}()
			<-started
			h.cancel()
			return nil, r.Context().Err()
		}
		h.release()
		return h.reply(http.StatusNoContent, nil)
	default:
		return h.reply(http.StatusNotFound, nil)
	}
}

// A canceled PATCH may still be reading req.Body after UpdateLexicalText
// returns. A subsequent request must not be able to overwrite those bytes.
func TestUpdateLexicalTextCanceledPatchBodyStaysOwned(t *testing.T) {
	const collection = InitialCollection
	h := &lexicalAliasRegressionTransport{
		collection: collection, firstDone: make(chan []byte, 1), releaseFirst: make(chan struct{}),
	}
	t.Cleanup(h.release)
	store := New("https://weaviate.test")
	store.Client.Transport = h
	g := content.Generation{ID: "gen-1", Collection: collection, SpaceID: "space@1", SpacesProjected: true}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	first := []content.SegmentLexicalUpdate{{SegmentID: "seg-1", LexicalText: "first lexical payload"}}
	if err := store.UpdateLexicalText(ctx, g, "org-1", "corpus-1", first); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled update err = %v, want context.Canceled", err)
	}
	second := []content.SegmentLexicalUpdate{{SegmentID: "seg-1", LexicalText: "second lexical payload with different bytes"}}
	if err := store.UpdateLexicalText(context.Background(), g, "org-1", "corpus-1", second); err != nil {
		t.Fatalf("second update: %v", err)
	}
	got := <-h.firstDone
	want := appendLexicalPatchBody(nil, collection, "obj-1", first[0].LexicalText, tenantName("org-1", "corpus-1", g.ID))
	if !bytes.Equal(got, want) {
		t.Fatalf("in-flight PATCH body mutated:\n got %s\nwant %s", got, want)
	}
	h.mu.Lock()
	patches := h.patches
	h.mu.Unlock()
	if patches != 2 {
		t.Fatalf("PATCH calls = %d, want 2", patches)
	}
}

// A panic inside a concurrent per-segment probe is recovered and surfaces as
// ErrUnavailable instead of crashing the process.
func TestUpdateLexicalTextProbePanicRecovered(t *testing.T) {
	h := newLexicalLatencyHTTP(lexicalProjectionBatch, 1, nil)
	h.latency = time.Millisecond
	h.truncate = true
	h.panicProbe = "seg-011"
	store, g := lexicalPerfStore(h)
	err := store.UpdateLexicalText(context.Background(), g, "org-1", "corpus-1", lexicalUpdates(lexicalProjectionBatch))
	if !errors.Is(err, retrieval.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

// lexical500mPerfLegacyPatchBody reproduces the map[string]any body that
// UpdateLexicalText used before the pre-encoded PATCH pipeline, so the fast
// encoder can be checked byte-for-byte and measured against it.
func lexical500mPerfLegacyPatchBody(class, objectID, lexicalText, tenant string) []byte {
	body := map[string]any{
		"class":      class,
		"id":         objectID,
		"properties": map[string]any{lexicalProperty: lexicalText},
	}
	if tenant != "" {
		body["tenant"] = tenant
	}
	raw, _ := json.Marshal(body)
	return raw
}

func TestLexical500mPerfPatchBodyMatchesLegacyJSON(t *testing.T) {
	cases := []struct {
		name        string
		class       string
		objectID    string
		lexicalText string
		tenant      string
	}{
		{name: "plain", class: "LexicalPerf", objectID: "obj-1", lexicalText: "solar panel installation", tenant: "tenant-a"},
		{name: "no tenant", class: "LexicalPerf", objectID: "obj-1", lexicalText: "solar panel installation"},
		{name: "controls", class: "LexicalPerf", objectID: "obj-2", lexicalText: "solar\nphotovoltaic\t\"array\"\\", tenant: "tenant-a"},
		{name: "html escapes", class: "LexicalPerf", objectID: "obj-3", lexicalText: "<script>&value</script>", tenant: "tenant-a"},
		{name: "line separators", class: "LexicalPerf", objectID: "obj-4", lexicalText: "a\u2028b\u2029c", tenant: "tenant-a"},
		{name: "invalid utf8", class: "LexicalPerf", objectID: "obj-5", lexicalText: string([]byte{'a', 0xff, 'b'}), tenant: "tenant-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := lexical500mPerfLegacyPatchBody(tc.class, tc.objectID, tc.lexicalText, tc.tenant)
			got := appendLexicalPatchBody(make([]byte, 0, len(want)+32), tc.class, tc.objectID, tc.lexicalText, tc.tenant)
			if !bytes.Equal(got, want) {
				t.Fatalf("fast PATCH body differs from legacy encoding:\n got %s\nwant %s", got, want)
			}
		})
	}
}

func BenchmarkLexical500mPerfPatchBody(b *testing.B) {
	const (
		class       = "LexicalPerf"
		objectID    = "obj-000123"
		lexicalText = "solar panel installation\nphotovoltaic array\nrenewable energy"
		tenant      = "tenant-a"
	)
	b.Run("legacy_map_json", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if len(lexical500mPerfLegacyPatchBody(class, objectID, lexicalText, tenant)) == 0 {
				b.Fatal("empty body")
			}
		}
	})
	b.Run("owned_preencoded", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			body := appendLexicalPatchBody(make([]byte, 0,
				estimateLexicalPatchBodyLen(class, objectID, lexicalText, tenant)),
				class, objectID, lexicalText, tenant)
			if len(body) == 0 {
				b.Fatal("empty body")
			}
		}
	})
}
