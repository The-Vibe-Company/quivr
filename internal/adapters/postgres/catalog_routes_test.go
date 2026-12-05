package postgres

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Both HTTP routes must authorize against the same batched lookup that
// obtained the filter mappings. This catches serial or duplicate routing
// reads as well as a batch returning a later Corpus's authorization error.
func TestCatalogRoutesBatchCorpusChecks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := queueWorkPool(t, ctx)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
 INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval,archived)
 VALUES ('example','corpus_a','a','','Corpus A','{}',false),
        ('example','corpus_b','b','','Corpus B','{}',false),
        ('example','corpus_z','z','','Corpus Z','{}',true);
 INSERT INTO projection_generations(id,collection,profile_version,active,metadata_projected,retrieval)
 VALUES ('default','fixture','1',true,true,'{"fields":[{"name":"metadata.topic","type":"string","roles":["filter"]}]}'),
        ('pinned','fixture','1',false,true,'{}');
 INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES('example','corpus_b','pinned')`); err != nil {
		t.Fatal(err)
	}
	trace := &facetSQLTracer{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer traced.Close()
	records := RecordStore{Pool: traced}
	wide := corpus.Scope{Organization: "example", Actions: []string{"content:read"}, Corpora: []string{"*"}}
	narrow := wide
	narrow.Corpora = []string{"corpus_a"}
	handler, err := httpapi.New(Store{Pool: traced}, content.Service{Catalog: records, Facets: records},
		retrieval.Service{Routing: ProjectionStore{Pool: traced}}, uploads.Service{},
		map[string]corpus.Scope{"wide": wide, "narrow": narrow}, []byte("fixture-catalog-cursor-key-000000"))
	if err != nil {
		t.Fatal(err)
	}
	t.Run("unfiltered", func(t *testing.T) {
		query := url.Values{"corpus_ids": {"corpus_a,corpus_b"}}
		req := httptest.NewRequest(http.MethodGet, "/v0/records?"+query.Encode(), nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer wide")
		resp := httptest.NewRecorder()
		trace.reset()
		handler.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK || strings.Contains(resp.Body.String(), "excluded_corpora") {
			t.Fatalf("unfiltered catalog returned %d: %s", resp.Code, resp.Body)
		}
		if controlReads := trace.count("projection_generations"); controlReads != 1 {
			t.Fatalf("got %d corpus authorization statements, want one", controlReads)
		}
		if trace.saw("g.spaces,g.ingestion_routing") {
			t.Fatal("unfiltered catalog fetched the generation's routing payload")
		}
	})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, tc := range []struct {
			ids, token, marker string
			status             int
		}{
			{"corpus_a,corpus_b", "wide", `"excluded_corpora":[{"corpus_id":"corpus_b"`, 200},
			{"corpus_0,corpus_z", "wide", `"code":"not_found"`, 404},
			{"corpus_z,corpus_zz", "wide", `"code":"corpus_archived"`, 409},
			{"corpus_z,corpus_zz\x00", "wide", `"code":"corpus_archived"`, 409},
			{"corpus_a,corpus_z", "narrow", `"code":"not_found"`, 404},
		} {
			t.Run(method+"/"+tc.ids+"/"+tc.token, func(t *testing.T) {
				query := url.Values{"corpus_ids": {tc.ids}, "metadata": {`[{"field":"metadata.topic","any_of":["guide"]}]`}}
				path := "/v0/records?" + query.Encode()
				body := ""
				if method == http.MethodPost {
					path = "/v0/facets"
					ids, err := json.Marshal(strings.Split(tc.ids, ","))
					if err != nil {
						t.Fatal(err)
					}
					body = `{"corpus_ids":` + string(ids) + `,"fields":[{"field":"metadata.topic"}]}`
				}
				req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("Authorization", "Bearer "+tc.token)
				req.Header.Set("Content-Type", "application/json")
				resp := httptest.NewRecorder()
				trace.reset()
				handler.ServeHTTP(resp, req)
				if resp.Code != tc.status || !strings.Contains(resp.Body.String(), tc.marker) {
					t.Fatalf("HTTP %d, expected %d with %s: %s", resp.Code, tc.status, tc.marker, resp.Body)
				}
				if controlReads := trace.count("projection_generations"); controlReads != 1 {
					t.Fatalf("got %d corpus/routing statements, want one", controlReads)
				}
			})
		}
	}
}
