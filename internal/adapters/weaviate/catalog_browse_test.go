package weaviate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

func TestCatalogBrowseKeyset(t *testing.T) {
	rest, grpc := realTenantStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	g := content.Generation{
		ID: "generation", Collection: fmt.Sprintf("CatalogBrowse%d", time.Now().UnixNano()),
		ItemKeywordsProjected: true, ModalityProjected: true,
	}
	if err := grpc.Bootstrap(ctx, g.Collection); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := rest.call(context.Background(), http.MethodDelete, "/v1/schema/"+g.Collection, nil, nil); err != nil {
			t.Error(err)
		}
	})
	const org, cid = "org", "corpus"
	older := time.Date(2026, 1, 1, 0, 0, 0, 53000, time.UTC)
	newer := older.Add(time.Microsecond)
	doc := func(record, version string, at *time.Time, modality string) retrieval.DocumentProjection {
		return retrieval.DocumentProjection{
			Namespace: "source", Version: content.Version{RecordID: record, ID: version, AcceptedAt: at},
			Segmentation: content.Segmentation{ID: "sg_" + version, Segments: []content.Segment{
				{ID: "s_" + version, Derivation: content.SegmentDerivation{Modality: modality}},
			}},
		}
	}
	x := doc("r2", "v2", &older, content.ModalityImage)
	if err := rest.Publish(ctx, g, org, cid, x.Namespace, x.Version, x.Segmentation); err != nil {
		t.Fatal(err)
	}
	if err := grpc.PublishDocuments(ctx, g, org, cid, []retrieval.DocumentProjection{
		x, // Replay the single-document write through the batch path.
		doc("r1", "v1", &newer, content.ModalityImage),
		doc("r3", "v3", &older, content.ModalityImage),
		doc("r3", "v4", &older, content.ModalityImage),
		doc("r5", "v5", nil, content.ModalityImage),
		doc("r6", "v6", nil, content.ModalityImage),
		doc("r7", "v7", &newer, content.ModalityText),
	}); err != nil {
		t.Fatal(err)
	}
	scope := corpus.Scope{Organization: org, Corpora: []string{cid}}
	q := content.RecordQuery{
		Modality:     content.ModalityImage,
		FilterRoutes: []content.CatalogFilterRoute{{CorpusID: cid, GenerationID: g.ID, Generation: g}},
	}
	for name, store := range map[string]*Store{"REST": rest, "gRPC": grpc} {
		for order, want := range map[content.RecordOrder][]string{
			content.AcceptedAtDesc: {"v1", "v4", "v3", "v2", "v6", "v5"},
			content.RecordIDOrder:  {"v1", "v2", "v3", "v4", "v5", "v6"},
		} {
			t.Run(name+"/"+string(order), func(t *testing.T) {
				q.Order = order
				seek, err := store.OpenCatalogBrowse(ctx, scope, q)
				if err != nil {
					t.Fatal(err)
				}
				var after content.CatalogPosition
				var got []string
				for range len(want) {
					hits, err := seek(ctx, after, 2)
					if err != nil {
						t.Fatal(err)
					}
					if len(hits) == 0 {
						break
					}
					for _, hit := range hits {
						got = append(got, hit.VersionID)
					}
					after = hits[len(hits)-1].CatalogPosition
				}
				if !slices.Equal(got, want) {
					t.Fatalf("traversed %v, want %v", got, want)
				}
			})
		}
	}
	// A pre-upgrade item in a null-capable schema still makes its generation
	// ineligible. Missing acceptance dates on legacy items are ambiguous.
	legacy := doc("r8", "v8", &older, content.ModalityImage)
	anchor := itemAnchor(g, org, cid, legacy.Namespace, legacy.Version, legacy.Segmentation, nil)
	delete(anchor.Properties, catalogIndexed)
	delete(anchor.Properties, catalogAcceptedAt)
	if err := grpc.insertBatch(ctx, []projectionObject{anchor}); err != nil {
		t.Fatal(err)
	}
	if err := rest.Publish(ctx, g, org, cid, legacy.Namespace, legacy.Version, legacy.Segmentation); err != nil {
		t.Fatal(err)
	}
	if _, err := grpc.OpenCatalogBrowse(ctx, scope, q); !errors.Is(err, errCatalogBrowseUnavailable) {
		t.Fatalf("legacy item should keep the generation on canonical fallback: %v", err)
	}
}

func TestCatalogBrowseRechecksExpiredSchema(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := New("http://projection.example")
		const schemaPath = "/v1/schema/" + InitialCollection
		const ready = `{
			"invertedIndexConfig":{"indexNullState":true},
			"properties":[
				{"name":"acceptedAt","dataType":["date"],"indexRangeFilters":true,"indexFilterable":true},
				{"name":"catalogIndexed","dataType":["boolean"],"indexFilterable":true},
				{"name":"modalities","dataType":["text[]"],"indexFilterable":true}
			]
		}`
		schema := `{"invertedIndexConfig":{"indexNullState":false}}`
		gets := 0
		s.Client.Transport = catalogProbeTransport(func(r *http.Request) (*http.Response, error) {
			var body string
			switch {
			case r.Method == http.MethodGet && r.URL.Path == schemaPath:
				gets++
				body = schema
			case r.Method == http.MethodPost && r.URL.Path == "/v1/graphql":
				body = `{"data":{"Get":{"QuivrTextV5":[]}}}`
			default:
				return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		scope := corpus.Scope{Organization: "org", Corpora: []string{"corpus"}}
		g := content.Generation{ID: "generation", Collection: InitialCollection, ItemKeywordsProjected: true, ModalityProjected: true}
		q := content.RecordQuery{FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: g.ID, Generation: g}}}
		check := func(want error, wantGets int) {
			t.Helper()
			_, err := s.OpenCatalogBrowse(ctx, scope, q)
			if !errors.Is(err, want) || gets != wantGets {
				t.Fatalf("catalog open returned %v after %d schema GETs, want %v after %d GETs", err, gets, want, wantGets)
			}
		}
		check(errCatalogBrowseUnavailable, 1)
		schema = ready
		check(nil, 2)
		check(nil, 2)
		// A collection recreated without null indexing must fall back after
		// the last positive probe expires.
		schema = `{"invertedIndexConfig":{"indexNullState":false}}`
		<-time.After(30 * time.Second)
		check(errCatalogBrowseUnavailable, 3)
	})
}

// catalogLegacyFake serves a ready schema for catalogLegacyCollection and
// answers the legacy-item probe from legacy, by generation ID. It counts
// every Weaviate request so tests can compare cold and warm opens.
type catalogLegacyFake struct {
	mu       sync.Mutex
	legacy   map[string]bool
	fail     bool
	gets     atomic.Int64
	probes   atomic.Int64
	probesBy map[string]int
}

const catalogLegacyCollection = "CatalogLegacy"

func newCatalogLegacyStore(t *testing.T) (*Store, *catalogLegacyFake) {
	t.Helper()
	fake := &catalogLegacyFake{legacy: map[string]bool{}, probesBy: map[string]int{}}
	s := New("http://projection.example")
	s.Client.Transport = catalogProbeTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/schema/"+catalogLegacyCollection:
			fake.gets.Add(1)
			body = `{
				"invertedIndexConfig":{"indexNullState":true},
				"properties":[
					{"name":"acceptedAt","dataType":["date"],"indexRangeFilters":true,"indexFilterable":true},
					{"name":"catalogIndexed","dataType":["boolean"],"indexFilterable":true},
					{"name":"modalities","dataType":["text[]"],"indexFilterable":true}
				]
			}`
		case r.Method == http.MethodPost && r.URL.Path == "/v1/graphql":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			query := string(raw)
			if !strings.Contains(query, catalogIndexed) {
				return nil, fmt.Errorf("unexpected query %s", query)
			}
			fake.probes.Add(1)
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if fake.fail {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
			rows := "[]"
			for generation, legacy := range fake.legacy {
				if strings.Contains(query, `\"`+generation+`\"`) {
					fake.probesBy[generation]++
					if legacy {
						rows = `[{"_additional":{"id":"legacy"}}]`
					}
				}
			}
			body = `{"data":{"Get":{"` + catalogLegacyCollection + `":` + rows + `}}}`
		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return s, fake
}

func (f *catalogLegacyFake) set(generation string, legacy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.legacy[generation] = legacy
}

func (f *catalogLegacyFake) calls() int64 { return f.gets.Load() + f.probes.Load() }

func catalogLegacyQuery(generations ...string) (corpus.Scope, content.RecordQuery) {
	scope := corpus.Scope{Organization: "org"}
	var q content.RecordQuery
	for _, id := range generations {
		corpusID := "corpus_" + id
		scope.Corpora = append(scope.Corpora, corpusID)
		g := content.Generation{ID: id, Collection: catalogLegacyCollection, ItemKeywordsProjected: true, ModalityProjected: true}
		q.FilterRoutes = append(q.FilterRoutes, content.CatalogFilterRoute{CorpusID: corpusID, GenerationID: id, Generation: g})
	}
	return scope, q
}

func TestCatalogBrowseCachesCleanLegacyProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s, fake := newCatalogLegacyStore(t)
		fake.set("clean", false)
		scope, q := catalogLegacyQuery("clean")
		open := func(want error, wantCalls int64) {
			t.Helper()
			before := fake.calls()
			if _, err := s.OpenCatalogBrowse(ctx, scope, q); !errors.Is(err, want) {
				t.Fatalf("catalog open returned %v, want %v", err, want)
			}
			if got := fake.calls() - before; got != wantCalls {
				t.Fatalf("catalog open made %d Weaviate calls, want %d", got, wantCalls)
			}
		}
		// Cold: schema GET plus legacy probe. Warm: schema GET only.
		open(nil, 2)
		open(nil, 1)
		open(nil, 1)
		// Another store has its own cache entry for the same route.
		other, otherFake := newCatalogLegacyStore(t)
		otherFake.set("clean", true)
		if _, err := other.OpenCatalogBrowse(ctx, scope, q); !errors.Is(err, errCatalogBrowseUnavailable) {
			t.Fatalf("a clean route on one store leaked into another: %v", err)
		}
		// A legacy item that appears later is seen once the clean answer expires.
		fake.set("clean", true)
		time.Sleep(catalogSchemaRefresh - time.Nanosecond)
		open(nil, 1)
		time.Sleep(time.Nanosecond)
		open(errCatalogBrowseUnavailable, 2)
	})
}

func TestCatalogBrowseNeverCachesLegacyOrFailedProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s, fake := newCatalogLegacyStore(t)
		fake.set("upgrading", true)
		fake.set("clean", false)
		scope, q := catalogLegacyQuery("upgrading")
		for range 3 {
			if _, err := s.OpenCatalogBrowse(ctx, scope, q); !errors.Is(err, errCatalogBrowseUnavailable) {
				t.Fatalf("route with legacy items opened: %v", err)
			}
		}
		if got := fake.probesBy["upgrading"]; got != 3 {
			t.Fatalf("legacy route probed %d times, want 3", got)
		}
		// Finishing the upgrade switches the route on the next open.
		fake.set("upgrading", false)
		if _, err := s.OpenCatalogBrowse(ctx, scope, q); err != nil {
			t.Fatalf("upgraded route still unavailable: %v", err)
		}
		// A failed probe is not recorded as clean.
		scope, q = catalogLegacyQuery("clean")
		fake.fail = true
		if _, err := s.OpenCatalogBrowse(ctx, scope, q); err == nil {
			t.Fatal("catalog open succeeded on a failed probe")
		}
		fake.fail = false
		fake.set("clean", true)
		if _, err := s.OpenCatalogBrowse(ctx, scope, q); !errors.Is(err, errCatalogBrowseUnavailable) {
			t.Fatalf("failed probe was cached as clean: %v", err)
		}
	})
}

func TestCatalogBrowseLegacyCacheConcurrentRoutes(t *testing.T) {
	ctx := t.Context()
	s, fake := newCatalogLegacyStore(t)
	generations := make([]string, 16)
	for i := range generations {
		generations[i] = fmt.Sprintf("gen%02d", i)
		fake.set(generations[i], i%4 == 0)
	}
	run := func() {
		var wg sync.WaitGroup
		for w := range 32 {
			wg.Go(func() {
				id := generations[w%len(generations)]
				scope, q := catalogLegacyQuery(id)
				_, err := s.OpenCatalogBrowse(ctx, scope, q)
				if legacy := w%len(generations)%4 == 0; legacy != errors.Is(err, errCatalogBrowseUnavailable) || (!legacy && err != nil) {
					t.Errorf("route %s returned %v", id, err)
				}
			})
		}
		wg.Wait()
	}
	run()
	coldProbes := fake.probes.Load()
	run()
	// Warm clean routes skip the probe; only the 4 legacy routes, opened
	// twice each, probe again.
	if warm := fake.probes.Load() - coldProbes; warm != 8 {
		t.Fatalf("warm pass made %d legacy probes, want 8", warm)
	}
}

func TestCatalogBrowseLegacyCacheBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c catalogLegacyCache
		s := New("http://projection.example")
		key := func(i int) catalogLegacyKey {
			return catalogLegacyKey{weak.Make(s), "C", "org", "corpus", strconv.Itoa(i)}
		}
		now := time.Now()
		for i := range catalogLegacyCap + 64 {
			c.record(key(i), now.Add(catalogSchemaRefresh))
		}
		if got := len(c.expiry); got != catalogLegacyCap {
			t.Fatalf("cache holds %d entries, want %d", got, catalogLegacyCap)
		}
		// Refreshing a remembered route evicts nothing.
		c.record(key(catalogLegacyCap+63), now.Add(catalogSchemaRefresh))
		if got := len(c.expiry); got != catalogLegacyCap || !c.fresh(key(catalogLegacyCap+63), now) {
			t.Fatalf("refresh changed the cache: %d entries", got)
		}
		// A lookup at expiry drops the entry.
		if c.fresh(key(catalogLegacyCap+63), now.Add(catalogSchemaRefresh)) || len(c.expiry) != catalogLegacyCap-1 {
			t.Fatal("expired entry reported fresh or kept")
		}
	})
}

type catalogProbeTransport func(*http.Request) (*http.Response, error)

func (f catalogProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
