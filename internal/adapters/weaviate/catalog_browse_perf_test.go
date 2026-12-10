package weaviate

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

const catalogBrowse500mPerfCollection = InitialCollection

type catalogBrowse500mPerfFake struct {
	mu      sync.Mutex
	legacy  map[string]bool
	probes  map[string]int
	schemas atomic.Int64
}

func catalogBrowse500mPerfNewStore(t *testing.T) (*Store, *catalogBrowse500mPerfFake) {
	t.Helper()
	fake := &catalogBrowse500mPerfFake{
		legacy: map[string]bool{},
		probes: map[string]int{},
	}
	s := New("http://catalog-500m.example")
	s.Client.Transport = catalogBrowse500mPerfTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/schema/"+catalogBrowse500mPerfCollection:
			fake.schemas.Add(1)
			return catalogBrowse500mPerfResponse(`{
				"invertedIndexConfig":{"indexNullState":true},
				"properties":[
					{"name":"acceptedAt","dataType":["date"],"indexRangeFilters":true,"indexFilterable":true},
					{"name":"catalogIndexed","dataType":["boolean"],"indexFilterable":true},
					{"name":"modalities","dataType":["text[]"],"indexFilterable":true}
				]
			}`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/v1/graphql":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			query := string(raw)
			if !strings.Contains(query, catalogIndexed) {
				return nil, fmt.Errorf("unexpected catalog query %s", query)
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			rows := "[]"
			for tenant, legacy := range fake.legacy {
				if strings.Contains(query, tenant) {
					fake.probes[tenant]++
					if legacy {
						rows = `[{"_additional":{"id":"legacy"}}]`
					}
				}
			}
			return catalogBrowse500mPerfResponse(`{"data":{"Get":{"` + catalogBrowse500mPerfCollection + `":` + rows + `}}}`), nil
		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	})
	return s, fake
}

func catalogBrowse500mPerfQuery(t *testing.T, fake *catalogBrowse500mPerfFake, org, corpusID, generationID string) (corpus.Scope, content.RecordQuery) {
	t.Helper()
	tenant := tenantName(org, corpusID, generationID)
	fake.mu.Lock()
	if _, ok := fake.legacy[tenant]; !ok {
		fake.legacy[tenant] = false
	}
	fake.mu.Unlock()
	g := content.Generation{
		ID: generationID, Collection: catalogBrowse500mPerfCollection,
		ItemKeywordsProjected: true, ModalityProjected: true,
	}
	return corpus.Scope{Organization: org, Corpora: []string{corpusID}}, content.RecordQuery{
		FilterRoutes: []content.CatalogFilterRoute{{
			CorpusID: corpusID, GenerationID: generationID, Generation: g,
		}},
	}
}

func catalogBrowse500mPerfProbes(fake *catalogBrowse500mPerfFake, org, corpusID, generationID string) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.probes[tenantName(org, corpusID, generationID)]
}

func catalogBrowse500mPerfSetLegacy(fake *catalogBrowse500mPerfFake, org, corpusID, generationID string, legacy bool) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.legacy[tenantName(org, corpusID, generationID)] = legacy
}

func catalogBrowse500mPerfResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

type catalogBrowse500mPerfTransport func(*http.Request) (*http.Response, error)

func (f catalogBrowse500mPerfTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCatalogBrowse500mPerfReadyCacheSkipsRepeatedProbes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, fake := catalogBrowse500mPerfNewStore(t)
		const org, corpusID, generationID = "org", "corpus", "generation"
		scope, q := catalogBrowse500mPerfQuery(t, fake, org, corpusID, generationID)
		open := func(want error) {
			t.Helper()
			if _, err := s.OpenCatalogBrowse(t.Context(), scope, q); !errors.Is(err, want) {
				t.Fatalf("catalog open returned %v, want %v", err, want)
			}
		}
		for range 8 {
			open(nil)
		}
		if got := catalogBrowse500mPerfProbes(fake, org, corpusID, generationID); got != 1 {
			t.Fatalf("8 opens made %d legacy probes, want 1", got)
		}
		// Another tenant keeps its own readiness answer.
		const otherCorpus = "corpus-other"
		otherScope, otherQ := catalogBrowse500mPerfQuery(t, fake, org, otherCorpus, generationID)
		if _, err := s.OpenCatalogBrowse(t.Context(), otherScope, otherQ); err != nil {
			t.Fatal(err)
		}
		if got := catalogBrowse500mPerfProbes(fake, org, otherCorpus, generationID); got != 1 {
			t.Fatalf("other tenant made %d legacy probes, want 1", got)
		}
		if got := catalogBrowse500mPerfProbes(fake, org, corpusID, generationID); got != 1 {
			t.Fatalf("first tenant was reprobed after another tenant opened: %d probes", got)
		}
		// A newly published legacy item is seen once the short answer expires.
		catalogBrowse500mPerfSetLegacy(fake, org, corpusID, generationID, true)
		<-time.After(catalogReadinessRefresh)
		open(errCatalogBrowseUnavailable)
		if got := catalogBrowse500mPerfProbes(fake, org, corpusID, generationID); got != 2 {
			t.Fatalf("expired tenant made %d legacy probes, want 2", got)
		}
	})
}

func TestCatalogBrowse500mPerfConcurrentOpensShareOneProbe(t *testing.T) {
	s, fake := catalogBrowse500mPerfNewStore(t)
	const org, corpusID, generationID = "org", "corpus", "concurrent"
	scope, q := catalogBrowse500mPerfQuery(t, fake, org, corpusID, generationID)
	const opens = 64
	var wg sync.WaitGroup
	for range opens {
		wg.Go(func() {
			if _, err := s.OpenCatalogBrowse(t.Context(), scope, q); err != nil {
				t.Errorf("concurrent catalog open: %v", err)
			}
		})
	}
	wg.Wait()
	if got := catalogBrowse500mPerfProbes(fake, org, corpusID, generationID); got != 1 {
		t.Fatalf("%d concurrent opens made %d legacy probes, want 1", opens, got)
	}
}

func TestCatalogBrowse500mPerfReadyCacheIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, fake := catalogBrowse500mPerfNewStore(t)
		for i := range catalogReadinessLimit + 1 {
			generationID := fmt.Sprintf("generation-%d", i)
			scope, q := catalogBrowse500mPerfQuery(t, fake, "org", "corpus", generationID)
			if _, err := s.OpenCatalogBrowse(t.Context(), scope, q); err != nil {
				t.Fatalf("catalog open %d: %v", i, err)
			}
		}
		catalogReadiness.Lock()
		size := len(catalogReadiness.expires)
		catalogReadiness.Unlock()
		if size > catalogReadinessLimit {
			t.Fatalf("readiness cache holds %d entries, limit is %d", size, catalogReadinessLimit)
		}
	})
}
