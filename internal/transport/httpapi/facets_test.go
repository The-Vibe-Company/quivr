package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

type facetRouting struct {
	generations map[string]content.Generation
	fail        error
	reads       atomic.Int64
}

func (r *facetRouting) Authorize(context.Context, corpus.Scope, []string) error { return nil }
func (r *facetRouting) Generation(_ context.Context, _, id string) (content.Generation, error) {
	r.reads.Add(1)
	return r.generations[id], r.fail
}

type facetStorage struct {
	query content.FacetQuery
	fail  error
	reads int
	fast  content.FacetCounts
}

func (s *facetStorage) CountFacetsFast(ctx context.Context, org string, q content.FacetQuery) (content.FacetCounts, error) {
	items, err := s.CountFacets(ctx, org, q)
	counts := s.fast
	counts.Items = items
	return counts, err
}

func (s *facetStorage) CountFacets(_ context.Context, _ string, q content.FacetQuery) ([]content.Facet, error) {
	s.reads++
	s.query = q
	out := []content.Facet{}
	for _, f := range q.Fields {
		out = append(out, content.Facet{Field: f.Field, Buckets: []content.FacetBucket{}})
	}
	return out, s.fail
}

// Owns the public wire and routing contract. Exact counts are owned by the
// real PostgreSQL test; this fake never implements aggregation or eligibility.
func TestFacetRequestAuthorizationAndRouting(t *testing.T) {
	fields := []corpus.Field{{Name: "rating", Type: "number", Roles: []string{"filter"}}}
	routing := &facetRouting{generations: map[string]content.Generation{"corpus_a": {ID: "g_a", MetadataProjected: true, Fields: fields}, "corpus_b": {ID: "g_b", MetadataProjected: true}}}
	storage := &facetStorage{}
	keys := map[string]corpus.Scope{catalogReader: {Organization: "org_a", Actions: []string{"content:read"}, Corpora: []string{"*"}}, catalogScoped: {Organization: "org_a", Actions: []string{"content:read"}, Corpora: []string{"corpus_a"}}, catalogDenied: {Organization: "org_a", Actions: []string{}, Corpora: []string{"*"}}}
	handler, err := httpapi.New(knownCorpora{}, content.Service{Facets: storage}, retrieval.Service{Routing: routing}, uploads.Service{}, keys, catalogCursorKey)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(checkedAPI(t, handler))
	defer server.Close()
	call := func(key, body string, status int) map[string]any {
		t.Helper()
		response, e := operationCall(t, server, "POST", "/v0/facets", key, "application/json", body)
		if response.StatusCode != status {
			t.Fatalf("%s status %d want %d: %v", body, response.StatusCode, status, e)
		}
		return e
	}
	common := `{"corpus_ids":["corpus_a","corpus_b"],"fields":[{"field":"metadata.language"}]}`
	asOf := time.Date(2026, 10, 9, 5, 0, 0, 0, time.FixedZone("CEST", 7200))
	storage.fast = content.FacetCounts{AsOf: &asOf, SampleFraction: 0.25}
	if got := call(catalogReader, common, 200); len(got) != 1 || storage.query.Fast || storage.query.Declared != nil {
		t.Fatalf("exact request answered %v from %#v", got, storage.query)
	}
	if len(storage.query.Records.FilterRoutes) != 2 || storage.query.Fields[0].Limit != 20 || storage.query.Fields[0].Type != "string" {
		t.Fatalf("resolved common request: %#v", storage.query)
	}
	// A fast request names each routed Corpus's filter fields, which a
	// snapshot counts, and relays how its counts were made.
	fast := call(catalogReader, `{"corpus_ids":["corpus_a","corpus_b"],"fields":[{"field":"metadata.language"}],"accuracy":"fast","modality":"image"}`, 200)
	if fast["as_of"] != "2026-10-09T03:00:00Z" || fast["approximate"] != true || fast["sample_fraction"] != 0.25 {
		t.Fatalf("fast markers: %v", fast)
	}
	// An approximate multi-corpus snapshot merge sets as_of and approximate
	// without sample_fraction.
	storage.fast = content.FacetCounts{AsOf: &asOf, Approximate: true}
	fastMerged := call(catalogReader, `{"corpus_ids":["corpus_a","corpus_b"],"fields":[{"field":"metadata.language"}],"accuracy":"fast","modality":"image"}`, 200)
	if fastMerged["as_of"] != "2026-10-09T03:00:00Z" || fastMerged["approximate"] != true || fastMerged["sample_fraction"] != nil {
		t.Fatalf("fast merged markers: %v", fastMerged)
	}
	if declared := storage.query.Declared["corpus_a"]; storage.query.Modality != "image" || !storage.query.Fast || len(declared) != len(corpus.CommonFilterFields())+1 || declared[len(declared)-1] != (content.FacetField{Field: "rating", Type: "number"}) {
		t.Fatalf("fast request: %#v", storage.query)
	}
	custom := `{"corpus_ids":["corpus_a","corpus_b"],"fields":[{"field":"rating"}],"filter":{"metadata":[{"field":"metadata.language","any_of":["en"]}],"source_namespaces":["source"]}}`
	excluded := call(catalogReader, custom, 200)["excluded_corpora"].([]any)
	if len(excluded) != 1 || excluded[0].(map[string]any)["corpus_id"] != "corpus_b" || excluded[0].(map[string]any)["fields"].([]any)[0] != "rating" || len(storage.query.Records.FilterRoutes) != 1 || storage.query.SourceNamespaces[0] != "source" {
		t.Fatalf("custom routing: %v %#v", excluded, storage.query)
	}
	numeric := `{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"}],"filter":{"metadata":[{"field":"rating","any_of":[2.5]}]}}`
	call(catalogReader, numeric, 200)
	if got := storage.query.Records.Metadata[0].AnyOf[0]; got != float64(2.5) {
		t.Fatalf("facet numeric filter value = %#v (%T), want float64(2.5)", got, got)
	}
	reads := routing.reads.Load()
	call(catalogScoped, custom, 404)
	call(catalogDenied, common, 403)
	if routing.reads.Load() != reads {
		t.Fatal("unauthorized Corpus reached mapping resolution")
	}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"corpus_ids":[],"fields":[{"field":"metadata.language"}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"}],"modality":"unsupported"}`, 422},
		{`{"corpus_ids":["corpus_a","corpus_a"],"fields":[{"field":"metadata.language"}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language","limit":101}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language","limit":1e1}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language","limit":0}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"},{"field":"metadata.language"}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language","interval":"day"}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.published_at"}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.published_at","interval":"hour"}]}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"}],"accepted_after":"2026-10-02T00:00:00Z","accepted_before":"2026-10-01T00:00:00Z"}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"}],"filter":{"metadata":[{"field":"rating","any_of":["2"]}]}}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"}],"query":"harbour"}`, 422},
		{`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"}],"accuracy":"approximate"}`, 422},
	} {
		call(catalogReader, tc.body, tc.status)
	}
	call(catalogReader, `{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.published_at","interval":"day"}]}`, 200)
	g := routing.generations["corpus_b"]
	g.Fields = []corpus.Field{{Name: "rating", Type: "string", Roles: []string{"filter"}}}
	routing.generations["corpus_b"] = g
	call(catalogReader, custom, 422)
	g.MetadataProjected = false
	routing.generations["corpus_b"] = g
	if got := call(catalogReader, common, 422); got["code"] != "metadata_filter_unavailable" {
		t.Fatal(got)
	}
	routing.fail = errors.New("offline")
	if got := call(catalogReader, common, 503); got["code"] != "content_unavailable" {
		t.Fatal(got)
	}
	routing.fail = nil
	g.MetadataProjected = true
	routing.generations["corpus_b"] = g
	storage.fail = errors.New("offline")
	if got := call(catalogReader, common, 503); got["code"] != "content_unavailable" {
		t.Fatal(got)
	}
}

// Owns execution bounds through the real handler with a controllable dependency.
// synctest advances fake time; this adds no wall-clock wait to the suite.
type blockedFacets struct {
	release chan struct{}
}

func (s blockedFacets) CountFacets(ctx context.Context, _ string, q content.FacetQuery) ([]content.Facet, error) {
	select {
	case <-s.release:
		out := make([]content.Facet, len(q.Fields))
		for i, f := range q.Fields {
			out[i] = content.Facet{Field: f.Field, Buckets: []content.FacetBucket{}}
		}
		return out, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func TestFacetCapacityAndDeadline(t *testing.T) {
	routing := &facetRouting{generations: map[string]content.Generation{"corpus_a": {ID: "g_a", MetadataProjected: true}}}
	keys := map[string]corpus.Scope{catalogReader: {Organization: "org_a", Actions: []string{"content:read"}, Corpora: []string{"*"}}}
	newHandler := func(release chan struct{}) http.Handler {
		t.Helper()
		h, err := httpapi.New(knownCorpora{}, content.Service{Facets: blockedFacets{release: release}}, retrieval.Service{Routing: routing}, uploads.Service{}, keys, catalogCursorKey)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	call := func(h http.Handler, ctx context.Context) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v0/facets", strings.NewReader(`{"corpus_ids":["corpus_a"],"fields":[{"field":"metadata.language"}]}`)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+catalogReader)
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(recorder, req)
		return recorder
	}

	// Saturated slots reject a 9th request after the 250ms admission wait, honor
	// early caller cancellation while waiting, and time out blocked slots at 25s.
	synctest.Test(t, func(t *testing.T) {
		handler := newHandler(nil)
		start := time.Now()
		done := make(chan *httptest.ResponseRecorder, 8)
		for i := 0; i < 8; i++ {
			go func() { done <- call(handler, context.Background()) }()
		}
		synctest.Wait()

		// Caller cancellation during admission wait returns immediately instead of waiting 250ms.
		cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		canceled := call(handler, cancelCtx)
		if canceled.Code != 503 || time.Since(start) != 50*time.Millisecond {
			t.Fatalf("canceled waiter: status=%d elapsed=%v, want 503 at 50ms", canceled.Code, time.Since(start))
		}

		// A saturated 9th request waits 250ms before failing closed with Retry-After.
		beforeReject := time.Now()
		rejected := call(handler, context.Background())
		if rejected.Code != 503 || rejected.Header().Get("Retry-After") != "1" || time.Since(beforeReject) != 250*time.Millisecond {
			t.Fatalf("capacity: status=%d retry=%q elapsed=%v", rejected.Code, rejected.Header().Get("Retry-After"), time.Since(beforeReject))
		}
		for i := 0; i < 8; i++ {
			response := <-done
			if response.Code != 503 {
				t.Fatalf("deadline status=%d: %s", response.Code, response.Body)
			}
		}
		if time.Since(start) != 25*time.Second {
			t.Fatalf("facet deadline %v, want 25s", time.Since(start))
		}
	})

	// When an in-flight slot finishes within the 250ms admission window, a queued
	// burst request is admitted and succeeds instead of getting a false 503.
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		handler := newHandler(release)
		start := time.Now()
		done := make(chan *httptest.ResponseRecorder, 8)
		for i := 0; i < 8; i++ {
			go func() { done <- call(handler, context.Background()) }()
		}
		synctest.Wait()

		burstDone := make(chan *httptest.ResponseRecorder, 1)
		go func() { burstDone <- call(handler, context.Background()) }()
		synctest.Wait()

		<-time.After(100 * time.Millisecond)
		close(release)
		burst := <-burstDone
		if burst.Code != 200 || time.Since(start) != 100*time.Millisecond {
			t.Fatalf("burst waiter: status=%d elapsed=%v, want 200 at 100ms", burst.Code, time.Since(start))
		}
		for i := 0; i < 8; i++ {
			if response := <-done; response.Code != 200 {
				t.Fatalf("released slot status=%d", response.Code)
			}
		}
	})
}

// timedRouting is a routing store whose every read costs one storage round
// trip of fake synctest time; a Corpus in panics reads panic.
type timedRouting struct {
	rtt        time.Duration
	panics     string
	incomplete bool
	checked    []string
}

func (timedRouting) Authorize(context.Context, corpus.Scope, []string) error { return nil }
func (r timedRouting) Generation(_ context.Context, _, id string) (content.Generation, error) {
	time.Sleep(r.rtt)
	if id == r.panics {
		panic("routing store bug")
	}
	return content.Generation{ID: "g_" + id, MetadataProjected: true, PersonsProjected: true}, nil
}

func (r *timedRouting) PersonsComplete(_ context.Context, _ string, ids []string) (bool, error) {
	time.Sleep(r.rtt)
	r.checked = append(r.checked, ids...)
	return !r.incomplete, nil
}

// Owns the routing reads of multi-Corpus listings and facet counts: they run
// concurrently. Person coverage costs one more read of the generations
// reached before the first error, even if a later read panics.
func TestMultiCorpusRoutingReadsOverlap(t *testing.T) {
	const rtt = 10 * time.Millisecond
	ids := []string{"corpus_a", "corpus_b"}
	requests := map[string]func(string) *http.Request{
		"records": func(field string) *http.Request {
			metadata := url.QueryEscape(`[{"field":"` + field + `","any_of":["en"]}]`)
			return httptest.NewRequest(http.MethodGet, "/v0/records?corpus_ids="+strings.Join(ids, ",")+"&metadata="+metadata, nil)
		},
		"facets": func(field string) *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/v0/facets", strings.NewReader(`{"corpus_ids":["corpus_a","corpus_b"],"fields":[{"field":"`+field+`"}]}`))
			req.Header.Set("Content-Type", "application/json")
			return req
		},
	}
	for name, request := range requests {
		for _, tc := range []struct {
			field, panics string
			incomplete    bool
			status        int
			checked       []string
		}{
			{"metadata.language", "", false, 200, nil},
			{"metadata.language", "corpus_b", false, 503, nil},
			{corpus.PersonsField, "", false, 200, []string{"g_corpus_a", "g_corpus_b"}},
			{corpus.PersonsField, "corpus_b", true, 422, []string{"g_corpus_a"}},
			{corpus.PersonsField, "corpus_a", true, 503, nil},
		} {
			t.Run(name+"/"+tc.field+"/panics="+tc.panics, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					keys := map[string]corpus.Scope{catalogReader: {Organization: "org_a", Actions: []string{"content:read"}, Corpora: []string{"*"}}}
					routing := &timedRouting{rtt: rtt, panics: tc.panics, incomplete: tc.incomplete}
					handler, err := httpapi.New(knownCorpora{}, content.Service{Catalog: &memoryCatalog{}, Facets: &facetStorage{}}, retrieval.Service{Routing: routing}, uploads.Service{}, keys, catalogCursorKey)
					if err != nil {
						t.Fatal(err)
					}
					req := request(tc.field)
					req.Header.Set("Authorization", "Bearer "+catalogReader)
					w := httptest.NewRecorder()
					started := time.Now()
					handler.ServeHTTP(w, req)
					elapsed := rtt
					if len(tc.checked) > 0 {
						elapsed += rtt
					}
					if w.Code != tc.status || time.Since(started) != elapsed || !slices.Equal(routing.checked, tc.checked) {
						t.Fatalf("status %d in %v, checked %v; want %d in %v, checked %v: %s", w.Code, time.Since(started), routing.checked, tc.status, elapsed, tc.checked, w.Body)
					}
				})
			})
		}
	}
}
