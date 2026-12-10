package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingTEI scores each text by its length so results are deterministic and
// independent of batch boundaries.
type countingTEI struct {
	srv   *httptest.Server
	calls atomic.Int64
	docs  atomic.Int64
}

func newCountingTEI(tb testing.TB) *countingTEI {
	tb.Helper()
	c := &countingTEI{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Texts []string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		c.calls.Add(1)
		c.docs.Add(int64(len(body.Texts)))
		var out strings.Builder
		out.WriteByte('[')
		for i, text := range body.Texts {
			if i > 0 {
				out.WriteByte(',')
			}
			raw := float64(len(text)%97) / 10
			fmt.Fprintf(&out, `{"index":%d,"score":%g,"raw_score":%g}`, i, 1/(1+float64(len(text)%13)), raw)
		}
		out.WriteByte(']')
		_, _ = w.Write([]byte(out.String()))
	}))
	tb.Cleanup(c.srv.Close)
	return c
}

func perfDocs(n, size int, salt string) []string {
	docs := make([]string, n)
	for i := range docs {
		head := fmt.Sprintf("%s passage %03d ", salt, i)
		docs[i] = head + strings.Repeat("harbour cranes coastal rail ", size/28+1)[:max(0, size-len(head))]
	}
	return docs
}

func perfConfig(endpoint string) configuration {
	return configuration{
		RerankEndpoint: endpoint, RerankModel: "m", RerankInstruction: "i", RerankScoreSpace: "logit",
		CacheScores: true, CacheMaxEntries: 4096, CacheTTLSeconds: 60,
	}
}

func TestDigestStringMatchesByteCopy(t *testing.T) {
	for _, s := range []string{"", "a", "grues portuaires trains électriques", strings.Repeat("x", 4097)} {
		if got, want := digestString(s), sha256.Sum256([]byte(s)); got != want {
			t.Fatalf("digestString(%q) = %x, want %x", s, got, want)
		}
	}
}

func TestScoreDocumentsWarmHitAllocations(t *testing.T) {
	tei := newCountingTEI(t)
	r := retriever{client: tei.srv.Client(), cache: &pairCache{}}
	cfg := perfConfig(tei.srv.URL)
	docs := perfDocs(40, 2048, "warm")
	cold, sent, err := r.scoreDocuments(t.Context(), cfg, "org", "harbour cranes", docs, 2)
	if err != nil || sent != len(docs) {
		t.Fatalf("cold call sent %d, err %v", sent, err)
	}
	calls := tei.calls.Load()
	allocs := testing.AllocsPerRun(50, func() {
		warm, sent, err := r.scoreDocuments(t.Context(), cfg, "org", "harbour cranes", docs, 2)
		if err != nil || sent != 0 || !slices.Equal(warm.Prob, cold.Prob) || !slices.Equal(warm.Raw, cold.Raw) {
			t.Fatalf("warm call sent %d, err %v", sent, err)
		}
	})
	// Only the two result slices remain: no passage copies and no batch hasher.
	if allocs > 2 {
		t.Fatalf("warm cache hit allocated %.0f times, want at most 2", allocs)
	}
	if tei.calls.Load() != calls {
		t.Fatal("warm cache hit reached the reranker")
	}
}

func TestScoreDocumentsTenantIsolationParity(t *testing.T) {
	tei := newCountingTEI(t)
	r := retriever{client: tei.srv.Client(), cache: &pairCache{}}
	base := perfConfig(tei.srv.URL)
	docs := perfDocs(8, 300, "iso")
	want, _, err := r.scoreDocuments(t.Context(), base, "org-a", "q", docs, 1)
	if err != nil {
		t.Fatal(err)
	}
	variants := []struct {
		name string
		org  string
		edit func(*configuration)
	}{
		{"organization", "org-b", func(*configuration) {}},
		{"endpoint", "org-a", func(c *configuration) { c.RerankEndpoint += "/" }},
		{"protocol", "org-a", func(c *configuration) { c.RerankProtocol = "tei" }},
		{"model", "org-a", func(c *configuration) { c.RerankModel = "m2" }},
		{"instruction", "org-a", func(c *configuration) { c.RerankInstruction = "i2" }},
		{"score space", "org-a", func(c *configuration) { c.RerankScoreSpace = "prob" }},
	}
	for _, v := range variants {
		cfg := base
		v.edit(&cfg)
		got, sent, err := r.scoreDocuments(t.Context(), cfg, v.org, "q", docs, 1)
		if err != nil || sent != len(docs) || !slices.Equal(got.Prob, want.Prob) {
			t.Fatalf("%s variant reused cached scores: sent %d, err %v", v.name, sent, err)
		}
	}
	if _, sent, _ := r.scoreDocuments(t.Context(), base, "org-a", "q2", docs, 1); sent != len(docs) {
		t.Fatalf("different query reused cached scores: sent %d", sent)
	}
	if _, sent, _ := r.scoreDocuments(t.Context(), base, "org-a", "q", docs, 1); sent != 0 {
		t.Fatalf("identical request missed the cache: sent %d", sent)
	}
}

func TestPairCacheTenantListPointerAndEviction(t *testing.T) {
	var c pairCache
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Unix(100, 0)
	key := func(org string, i int) pairKey {
		k := pairKey{organizationID: org}
		k.doc[0] = byte(i)
		return k
	}
	for i := range 5 {
		c.putLocked(key("a", i), pairScore{raw: float64(i)}, now, time.Minute, 3)
		c.putLocked(key("b", i), pairScore{raw: float64(i)}, now, time.Minute, 2)
	}
	if c.tenants["a"].Len() != 3 || c.tenants["b"].Len() != 2 || c.recent.Len() != 5 || len(c.entries) != 5 {
		t.Fatalf("tenant sizes a=%d b=%d global=%d entries=%d", c.tenants["a"].Len(), c.tenants["b"].Len(), c.recent.Len(), len(c.entries))
	}
	for k, e := range c.entries {
		if e.tenant != c.tenants[k.organizationID] {
			t.Fatalf("entry %v points at another tenant list", k)
		}
	}
	// Expire every entry of b; its tenant list must be dropped from the map.
	for i := 3; i < 5; i++ {
		if _, ok := c.getLocked(key("b", i), now.Add(time.Hour), 2*time.Hour); ok {
			t.Fatal("expired entry reused")
		}
	}
	if _, ok := c.tenants["b"]; ok || c.recent.Len() != 3 {
		t.Fatalf("empty tenant list kept: tenants=%d global=%d", len(c.tenants), c.recent.Len())
	}
	// A recreated tenant gets a fresh list that entries point at.
	c.putLocked(key("b", 9), pairScore{}, now, time.Minute, 2)
	if e := c.entries[key("b", 9)]; e.tenant != c.tenants["b"] || e.tenant.Len() != 1 {
		t.Fatal("recreated tenant list is not shared by its entry")
	}
	// Global ceiling still evicts the least recently used entry across tenants.
	c.getLocked(key("a", 2), now, time.Minute)
	c.getLocked(key("a", 4), now, time.Minute)
	oldest := c.recent.Back().Value.(*pairEntry).key
	for i := range maxCacheMaxEntries - c.recent.Len() + 1 {
		k := pairKey{organizationID: "z"}
		k.doc[0], k.doc[1], k.doc[2] = byte(i), byte(i>>8), byte(i>>16)
		c.putLocked(k, pairScore{}, now, time.Minute, maxCacheMaxEntries)
	}
	if c.recent.Len() != maxCacheMaxEntries {
		t.Fatalf("global entries = %d, want %d", c.recent.Len(), maxCacheMaxEntries)
	}
	if _, ok := c.entries[oldest]; ok {
		t.Fatalf("global ceiling kept least recently used entry %v", oldest)
	}
	if e := c.entries[key("a", 2)]; e == nil || e.tenant != c.tenants["a"] || c.tenants["a"].Len() != 2 {
		t.Fatal("global eviction corrupted the surviving tenant list")
	}
}

func TestScoreDocumentsConcurrentTenantsRace(t *testing.T) {
	tei := newCountingTEI(t)
	r := retriever{client: tei.srv.Client(), cache: &pairCache{}}
	cfg := perfConfig(tei.srv.URL)
	cfg.CacheMaxEntries = 16
	orgs := []string{"a", "b", "c"}
	want := make(map[string]rerankScores)
	for _, org := range orgs {
		docs := perfDocs(24, 200, org)
		s, err := r.callRerankerSharded(t.Context(), cfg, "q", docs, 1)
		if err != nil {
			t.Fatal(err)
		}
		want[org] = s
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := range 12 {
		wg.Go(func() {
			org := orgs[g%len(orgs)]
			docs := perfDocs(24, 200, org)
			for range 20 {
				got, _, err := r.scoreDocuments(context.Background(), cfg, org, "q", docs, 1+g%2)
				if err != nil {
					errs <- err
					return
				}
				if !slices.Equal(got.Prob, want[org].Prob) || !slices.Equal(got.Raw, want[org].Raw) {
					errs <- fmt.Errorf("org %s received mismatched scores", org)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	r.cache.mu.Lock()
	defer r.cache.mu.Unlock()
	for org, tenant := range r.cache.tenants {
		if tenant.Len() > cfg.CacheMaxEntries {
			t.Fatalf("tenant %s holds %d entries, limit %d", org, tenant.Len(), cfg.CacheMaxEntries)
		}
	}
}

func BenchmarkScoreDocumentsWarm(b *testing.B) {
	for _, size := range []int{512, 4096} {
		b.Run(fmt.Sprintf("docs=40/bytes=%d", size), func(b *testing.B) {
			tei := newCountingTEI(b)
			r := retriever{client: tei.srv.Client(), cache: &pairCache{}}
			cfg := perfConfig(tei.srv.URL)
			docs := perfDocs(40, size, "bench")
			query := strings.Repeat("harbour cranes coastal rail ", 4)
			if _, _, err := r.scoreDocuments(b.Context(), cfg, "org", query, docs, 2); err != nil {
				b.Fatal(err)
			}
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, sent, err := r.scoreDocuments(ctx, cfg, "org", query, docs, 2); err != nil || sent != 0 {
					b.Fatalf("sent %d, err %v", sent, err)
				}
			}
		})
	}
}

func BenchmarkPairCacheGetLocked(b *testing.B) {
	var c pairCache
	now := time.Unix(100, 0)
	keys := make([]pairKey, 256)
	for i := range keys {
		keys[i] = pairKey{organizationID: fmt.Sprintf("org-%d", i%8)}
		keys[i].doc[0], keys[i].doc[1] = byte(i), byte(i>>8)
		c.putLocked(keys[i], pairScore{}, now, time.Minute, 4096)
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, ok := c.getLocked(keys[i&255], now, time.Minute); !ok {
			b.Fatal("miss")
		}
		i++
	}
}
