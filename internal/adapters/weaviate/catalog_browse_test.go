package weaviate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

func TestCatalogReadinessPanicReleasesFlight(t *testing.T) {
	key := catalogReadinessKey{
		store: New("https://weaviate.test"), org: "panic-org",
		corpusID: "panic-corpus", generationID: "panic-generation",
	}
	started := make(chan struct{})
	release := make(chan struct{})
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_ = catalogReadinessReady(context.Background(), key, func() error {
			close(started)
			<-release
			panic("catalog readiness probe panic")
		})
	}()
	<-started
	catalogReadiness.Lock()
	flight := catalogReadiness.flights[key]
	catalogReadiness.Unlock()
	if flight == nil {
		t.Fatal("readiness flight was not registered")
	}
	close(release)
	if got := <-panicked; got == nil {
		t.Fatal("probe panic did not propagate")
	}
	select {
	case <-flight.done:
	default:
		t.Fatal("readiness flight was not closed after panic")
	}
	if !errors.Is(flight.err, retrieval.ErrUnavailable) {
		t.Fatalf("flight err = %v, want ErrUnavailable", flight.err)
	}
	catalogReadiness.Lock()
	_, exists := catalogReadiness.flights[key]
	catalogReadiness.Unlock()
	if exists {
		t.Fatal("readiness flight map entry survived panic")
	}
}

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

// catalogLegacyFake serves the schema of catalogLegacyCollection and answers
// the legacy-item probe from legacy, by generation ID. With rendezvous set,
// each schema read and probe waits for the other to arrive, so an open that
// runs them one after the other times out.
type catalogLegacyFake struct {
	mu          sync.Mutex
	legacy      map[string]bool
	fail        bool
	unready     bool
	rendezvous  bool
	schemaSeen  chan struct{}
	probeSeen   chan struct{}
	schemaOnce  sync.Once
	probeOnce   sync.Once
	gets        atomic.Int64
	probes      atomic.Int64
	probedRoute map[string]int
}

const catalogLegacyCollection = "CatalogLegacy"

func newCatalogLegacyStore(t *testing.T) (*Store, *catalogLegacyFake) {
	t.Helper()
	fake := &catalogLegacyFake{
		legacy: map[string]bool{}, probedRoute: map[string]int{},
		schemaSeen: make(chan struct{}), probeSeen: make(chan struct{}),
	}
	meet := func(r *http.Request, mine *sync.Once, signal, other chan struct{}) error {
		if !fake.rendezvous {
			return nil
		}
		mine.Do(func() { close(signal) })
		select {
		case <-other:
			return nil
		case <-r.Context().Done():
			return r.Context().Err()
		}
	}
	s := New("http://projection.example")
	s.Client.Transport = catalogProbeTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/schema/"+catalogLegacyCollection:
			fake.gets.Add(1)
			if err := meet(r, &fake.schemaOnce, fake.schemaSeen, fake.probeSeen); err != nil {
				return nil, err
			}
			fake.mu.Lock()
			unready := fake.unready
			fake.mu.Unlock()
			if unready {
				body = `{"invertedIndexConfig":{"indexNullState":false}}`
				break
			}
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
			if err := meet(r, &fake.probeOnce, fake.probeSeen, fake.schemaSeen); err != nil {
				return nil, err
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if fake.fail {
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			}
			rows := "[]"
			for generation, legacy := range fake.legacy {
				if strings.Contains(query, `\"`+generation+`\"`) {
					fake.probedRoute[generation]++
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

func TestCatalogBrowseOverlapsLegacyProbeWithSchemaRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, fake := newCatalogLegacyStore(t)
		fake.rendezvous = true
		fake.set("clean", false)
		scope, q := catalogLegacyQuery("clean")
		if _, err := s.OpenCatalogBrowse(t.Context(), scope, q); err != nil {
			t.Fatalf("schema read and legacy probe did not overlap: %v", err)
		}
		if gets, probes := fake.gets.Load(), fake.probes.Load(); gets != 1 || probes != 1 {
			t.Fatalf("open made %d schema reads and %d probes, want 1 and 1", gets, probes)
		}
	})
}

func TestCatalogBrowseDetectsLegacyItemsOnEveryOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s, fake := newCatalogLegacyStore(t)
		fake.set("route", false)
		scope, q := catalogLegacyQuery("route")
		open := func(want error) {
			t.Helper()
			if _, err := s.OpenCatalogBrowse(ctx, scope, q); !errors.Is(err, want) {
				t.Fatalf("catalog open returned %v, want %v", err, want)
			}
		}
		open(nil)
		// A legacy item written after a clean open is seen on the next one.
		fake.set("route", true)
		open(errCatalogBrowseUnavailable)
		open(errCatalogBrowseUnavailable)
		// Finishing the upgrade switches the route on the next open.
		fake.set("route", false)
		open(nil)
		if got := fake.probedRoute["route"]; got != 4 {
			t.Fatalf("route probed %d times over 4 opens", got)
		}
		fake.fail = true
		if _, err := s.OpenCatalogBrowse(ctx, scope, q); err == nil {
			t.Fatal("catalog open succeeded on a failed probe")
		}
		// An unready schema wins over the failing probe that runs with it.
		fake.unready = true
		open(errCatalogBrowseUnavailable)
	})
}

type catalogHiddenResolver struct{ visibility.Resolver }

func (catalogHiddenResolver) Sources(context.Context, string, string, []string) (visibility.Sources, error) {
	return visibility.Sources{}, nil
}

func TestCatalogBrowseIgnoresLegacyItemsOnHiddenRoutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, fake := newCatalogLegacyStore(t)
		s.Visibility = catalogHiddenResolver{}
		fake.set("hidden", true)
		scope, q := catalogLegacyQuery("hidden")
		ctx := visibility.WithPrincipals(t.Context(), []string{"user"})
		if _, err := s.OpenCatalogBrowse(ctx, scope, q); err != nil {
			t.Fatalf("legacy items on a route visibility removes blocked the open: %v", err)
		}
	})
}

func TestCatalogBrowseConcurrentLegacyProbes(t *testing.T) {
	ctx := t.Context()
	s, fake := newCatalogLegacyStore(t)
	generations := make([]string, 16)
	for i := range generations {
		generations[i] = fmt.Sprintf("gen%02d", i)
		fake.set(generations[i], i%4 == 0)
	}
	const opens = 64
	var wg sync.WaitGroup
	for w := range opens {
		wg.Go(func() {
			i := w % len(generations)
			scope, q := catalogLegacyQuery(generations[i], generations[(i+1)%len(generations)])
			_, err := s.OpenCatalogBrowse(ctx, scope, q)
			legacy := i%4 == 0 || (i+1)%len(generations)%4 == 0
			if legacy != errors.Is(err, errCatalogBrowseUnavailable) || (!legacy && err != nil) {
				t.Errorf("routes %d and %d returned %v", i, (i+1)%len(generations), err)
			}
		})
	}
	wg.Wait()
	if got := fake.probes.Load(); got != 2*opens {
		t.Fatalf("%d opens of 2 routes made %d probes", opens, got)
	}
}

type catalogProbeTransport func(*http.Request) (*http.Response, error)

func (f catalogProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
