package plugin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestSearchCachesOnlySuccessfulPairScores(t *testing.T) {
	t.Setenv("RERANKER_API_KEY", "")
	batches := make(chan []string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Texts []string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "bad request", 400)
			return
		}
		batches <- request.Texts
		if request.Texts[0] == "bad" {
			fmt.Fprint(w, "[]")
			return
		}
		output := make([]map[string]int, len(request.Texts))
		for i, doc := range request.Texts {
			output[i] = map[string]int{"index": i, "score": len(doc)}
		}
		if err := json.NewEncoder(w).Encode(output); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	r := New()
	search := func(query, model string, docs ...string) []quivrplugin.RankedHit {
		t.Helper()
		req := searchRequest(server.URL, fmt.Sprintf(`,"cache_scores":true,"model":%q,"fallback_on_error":false`, model))
		req.Query.Text = query
		req.Served[0].Candidates = make([]quivrplugin.Candidate, len(docs))
		for i, doc := range docs {
			req.Served[0].Candidates[i] = quivrplugin.Candidate{SegmentID: fmt.Sprint(i), Text: doc}
		}
		answer, err := r.Search(t.Context(), req)
		if docs[0] == "bad" {
			if err == nil {
				t.Fatal("invalid batch returned a ranking")
			}
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return answer.Ranking
	}
	wantBatch := func(want ...string) {
		t.Helper()
		select {
		case got := <-batches:
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("scored %q, want %q", got, want)
			}
		default:
			t.Fatalf("no call for %q", want)
		}
	}
	search("query", "fixed", "a", "bb")
	wantBatch("a", "bb")
	got := search("query", "fixed", "ccc", "bb", "ccc")
	wantBatch("ccc")
	if len(got) != 3 || got[0].SegmentID != "0" || got[1].SegmentID != "2" || got[2].SegmentID != "1" ||
		got[0].Score != 3 || got[1].Score != 3 || got[2].Score != 2 {
		t.Fatalf("partial cache results lost scores or tie order: %+v", got)
	}
	search("query", "fixed", "ccc", "bb", "ccc")
	if len(batches) != 0 {
		t.Fatal("complete cache hit reached the scorer")
	}
	search("query", "new-model", "bb")
	wantBatch("bb")
	search("different query", "fixed", "bb")
	wantBatch("bb")
	for range 2 {
		search("query", "fixed", "bad")
		wantBatch("bad")
	}
}

func TestSearchScopesCachedPairScoresByOrganization(t *testing.T) {
	t.Setenv("RERANKER_API_KEY", "")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `[{"index":0,"score":%d}]`, calls.Add(1))
	}))
	defer server.Close()

	r := New()
	req := searchRequest(server.URL, `,"cache_scores":true,"model":"fixed","fallback_on_error":false`)
	req.Served[0].Candidates = []quivrplugin.Candidate{{SegmentID: "a", Text: "same passage"}}
	for _, test := range []struct {
		organizationID string
		wantScore      float64
	}{
		{"org-a", 1},
		{"org-b", 2},
		{"org-a", 1},
		{"org-b", 2},
	} {
		req.OrganizationID = test.organizationID
		answer, err := r.Search(t.Context(), req)
		if err != nil {
			t.Fatalf("search for organization %q: %v", req.OrganizationID, err)
		}
		if len(answer.Ranking) != 1 || answer.Ranking[0].Score != test.wantScore {
			t.Fatalf("ranking for organization %q = %+v, want one hit with score %g", req.OrganizationID, answer.Ranking, test.wantScore)
		}
	}
}

func TestPairCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := pairCache{capacity: 2}
	a, b, d := pairKey{model: "a"}, pairKey{model: "b"}, pairKey{model: "d"}
	c.put(a, 1)
	c.put(b, 2)
	if s, ok := c.get(a); !ok || s != 1 {
		t.Fatalf("recent score = %v, %v", s, ok)
	}
	c.put(d, 3)
	if _, ok := c.get(b); ok {
		t.Fatal("least recently used score survived eviction")
	}
	if s, ok := c.get(a); !ok || s != 1 {
		t.Fatalf("evicted the recently read score: %v, %v", s, ok)
	}
}

func TestPairCacheConcurrentReadersAndWriters(t *testing.T) {
	c := pairCache{capacity: 4}
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := range 16 {
		workers.Go(func() {
			<-start
			key := pairKey{doc: [32]byte{byte(i)}}
			for range 32 {
				c.put(key, float64(i))
				if got, ok := c.get(key); ok && got != float64(i) {
					t.Errorf("pair %d read another pair's score %g", i, got)
				}
			}
		})
	}
	close(start)
	workers.Wait()
	if got := len(c.entries); got != 4 {
		t.Fatalf("cache has %d entries, want 4", got)
	}
}
