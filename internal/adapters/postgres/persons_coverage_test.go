package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/app"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

// Owns public browse and facet coverage against real PostgreSQL, including
// the previous writer's upsert and cutover to a rebuilt generation.
func TestPersonsCatalogCoverageAcrossRebuild(t *testing.T) {
	parallelAdapterTest(t)
	const key = "persons-fixture-key-0123456789abcdef"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	if err := app.BootstrapDatabase(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	org := fmt.Sprintf("persons-adapter-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write", "content:read"}, Corpora: []string{"*"}}
	corpora := postgres.Store{Pool: pool}
	c, _, err := (corpus.Service{Store: corpora}).Create(ctx, scope, corpus.CreateInput{Key: "persons", Name: "Persons"})
	if err != nil {
		t.Fatal(err)
	}
	projection := postgres.ProjectionStore{Pool: pool}
	g, err := projection.Generation(ctx, org, c.ID)
	if err != nil || !g.PersonsProjected {
		t.Fatalf("new Corpus generation = %+v, %v", g, err)
	}
	store := contentStores(pool)
	records := postgres.RecordStore{Pool: pool}
	routing := &personsCatalogRouting{ProjectionStore: projection}
	search := retrieval.Service{Routing: routing}
	// A persons browse must use the scoped SQL snapshot and cannot use the
	// optional external accelerator (which is intentionally absent here).
	catalog := content.RoutedCatalog{RecordCatalog: records}
	api, err := httpapi.New(corpora, content.Service{Catalog: catalog, Facets: records}, search, uploads.Service{},
		map[string]corpus.Scope{key: scope}, []byte("persons-fixture-cursor-0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		res := httptest.NewRecorder()
		api.ServeHTTP(res, req)
		var data map[string]any
		if err := json.Unmarshal(res.Body.Bytes(), &data); res.Code != want || err != nil {
			t.Fatalf("%s %s: got %d %s, want %d (decode: %v)", method, path, res.Code, res.Body.String(), want, err)
		}
		return data
	}
	base := "/v0/records?corpus_id=" + url.QueryEscape(c.ID)
	filtered := base + "&metadata=" + url.QueryEscape(`[{"field":"metadata.persons","any_of":["Ada Lovelace"]}]`)
	facets := fmt.Sprintf(`{"corpus_ids":[%q],"fields":[{"field":"metadata.persons"}]}`, c.ID)
	fastFacets := strings.TrimSuffix(facets, "}") + `,"accuracy":"fast"}`
	language := fmt.Sprintf(`{"corpus_ids":[%q],"fields":[{"field":"metadata.language"}]}`, c.ID)
	seg := rebuildSegmentation(t, ctx, store, scope, c.ID, "record")
	v := content.Version{ID: seg.VersionID, Extensions: content.Extensions{"quivr.metadata": {
		SchemaVersion: "1", Data: map[string]any{"language": "en", "persons": []any{"Ada Lovelace"}},
	}}}
	save := func(g content.Generation, complete bool) {
		t.Helper()
		// With no marker, this has the same stored representation as the
		// previous writer's field list and its unchanged upsert statement.
		if err := records.SaveProjectionMetadata(ctx, org, v.ID, g.ID, content.CatalogMetadata(v, g, complete)); err != nil {
			t.Fatal(err)
		}
	}
	mustRefuse := func() {
		t.Helper()
		for _, response := range []map[string]any{
			call(http.MethodGet, filtered, "", 422),
			call(http.MethodPost, "/v0/facets", facets, 422),
		} {
			if response["code"] != "metadata_filter_unavailable" {
				t.Fatalf("person request got %v", response)
			}
		}
	}
	mustList := func(path string) {
		t.Helper()
		items, _ := call(http.MethodGet, path, "", 200)["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["current_version_id"] != v.ID {
			t.Fatalf("list %s returned %v, want version %s", path, items, v.ID)
		}
	}
	mustFacet := func(body, field, value string) {
		t.Helper()
		items, _ := call(http.MethodPost, "/v0/facets", body, 200)["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("facet %s returned %v", field, items)
		}
		item := items[0].(map[string]any)
		buckets, _ := item["buckets"].([]any)
		if len(buckets) != 1 || item["field"] != field {
			t.Fatalf("facet %s returned %v", field, items)
		}
		bucket := buckets[0].(map[string]any)
		if bucket["value"] != value || bucket["count"] != float64(1) {
			t.Fatalf("facet %s returned %v, want %q count 1", field, buckets, value)
		}
	}

	save(g, true)
	if err := store.Promote(ctx, org, seg, g); err != nil {
		t.Fatal(err)
	}
	mustList(filtered)
	mustFacet(facets, corpus.PersonsField, "Ada Lovelace")

	// Force the previous writer to commit after the HTTP coverage probe but
	// before the catalog data read. The SQL snapshot must still refuse.
	for _, request := range []struct {
		method, url, body string
	}{
		{http.MethodGet, filtered, ""},
		{http.MethodPost, "/v0/facets", facets},
		{http.MethodPost, "/v0/facets", fastFacets},
	} {
		save(g, true)
		routing.afterCheck = func() { save(g, false) }
		got := call(request.method, request.url, request.body, 422)
		if got["code"] != "metadata_filter_unavailable" || routing.afterCheck != nil {
			t.Fatalf("previous writer between routing and data read: %v", got)
		}
	}
	mustRefuse()
	mustList(base)
	mustFacet(language, "metadata.language", "en")

	op, err := store.AcceptRebuild(ctx, org, c.ID, "persons-rebuild", []byte(`{"idempotency_key":"persons-rebuild"}`))
	if err != nil {
		t.Fatal(err)
	}
	target, err := store.BeginRebuild(ctx, org, op.ID)
	if err != nil || !target.Generation.PersonsProjected {
		t.Fatalf("rebuild target = %+v, %v", target, err)
	}
	save(target.Generation, true)
	mustRefuse() // Only the active route controls readiness.
	if covered, err := store.CoverRebuild(ctx, org, op.ID, seg, nil); err != nil || !covered {
		t.Fatalf("cover = %v, %v", covered, err)
	}
	if activated, err := store.ActivateRebuild(ctx, org, op.ID); err != nil || !activated {
		t.Fatalf("activate = %v, %v", activated, err)
	}
	mustList(filtered)
	mustFacet(facets, corpus.PersonsField, "Ada Lovelace")
	mustFacet(fastFacets, corpus.PersonsField, "Ada Lovelace")
}

type personsCatalogRouting struct {
	postgres.ProjectionStore
	afterCheck func()
}

func (r *personsCatalogRouting) PersonsComplete(ctx context.Context, org string, generations []string) (bool, error) {
	complete, err := r.ProjectionStore.PersonsComplete(ctx, org, generations)
	if f := r.afterCheck; f != nil {
		r.afterCheck = nil
		f()
	}
	return complete, err
}
