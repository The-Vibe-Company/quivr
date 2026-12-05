package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/transport/httpapi"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BenchmarkHybridLeanFilteredBrowse compares both paths through the HTTP
// handler using the same disposable PG and Weaviate fixture. In addition to
// QUIVR_ADAPTER_CONFIG, set QUIVR_CATALOG_WEAVIATE_URL to a disposable pinned
// Weaviate server and QUIVR_CATALOG_WEAVIATE_GRPC to its gRPC address.
func BenchmarkHybridLeanFilteredBrowse(b *testing.B) {
	endpoint := os.Getenv("QUIVR_CATALOG_WEAVIATE_URL")
	if endpoint == "" {
		b.Skip("set QUIVR_CATALOG_WEAVIATE_URL for the paired measurement")
	}
	const (
		org           = "catalog-fixture"
		cid           = "corpus"
		token         = "fixture-reader"
		sparseMatches = 10010
		newerNoise    = 16400
		pageSize      = 100
	)
	ctx := b.Context()
	pool := queueWorkPool(b, ctx)
	if err := Migrate(ctx, pool); err != nil {
		b.Fatal(err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		b.Fatal(err)
	}
	seedQueueCorpus(b, ctx, pool, org)
	exec := func(sql string, args ...any) {
		b.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			b.Fatal(err)
		}
	}
	index, closeIndex, err := weaviate.NewWithTransport(endpoint, os.Getenv("QUIVR_CATALOG_WEAVIATE_GRPC"), outbound.TLS{})
	if err != nil {
		b.Fatal(err)
	}
	defer closeIndex()
	collection := fmt.Sprintf("BrowseFixture%d", time.Now().UnixNano())
	if err := index.Bootstrap(ctx, collection); err != nil {
		b.Fatal(err)
	}
	defer func() {
		req, _ := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodDelete, endpoint+"/v1/schema/"+collection, nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	routes := ProjectionStore{Pool: pool}
	if err := routes.BootstrapGeneration(ctx, collection, "space"); err != nil {
		b.Fatal(err)
	}
	g, err := routes.Generation(ctx, org, cid)
	if err != nil {
		b.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 500000, time.UTC)
	exec(`INSERT INTO visibility_grants(organization,corpus_id,source_namespace,visibility,allowed_principals)
 VALUES ($1,$2,'articles','public','{}')`, org, cid)
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT $1,'r'||lpad(i::text,5,'0'),$2,'articles',i::text,'v'||lpad(i::text,5,'0')
 FROM generate_series(1,$3::int) i`, org, cid, sparseMatches+newerNoise)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 SELECT organization,current_version_id,id,'text',current_version_id,1,'','{}','blob','blob',true
 FROM records WHERE organization=$1`, org)
	exec(`UPDATE records SET current_accepted_at=$2::timestamptz+(record_key::int/2)*interval '1 microsecond'
 WHERE organization=$1 AND record_key::int>8`, org, at)
	exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT organization,current_version_id,$2,jsonb_build_object('metadata.language',CASE WHEN record_key::int<=$3 THEN 'en' ELSE 'fr' END)
 FROM records WHERE organization=$1`, org, g.ID, sparseMatches)
	// These three changes have deliberately not made it to the index.
	exec(`UPDATE records SET record_acl=ARRAY['user:other'] WHERE organization=$1 AND id='r10010'`, org)
	exec(`UPDATE records SET withdrawn=true WHERE organization=$1 AND id='r10009'`, org)
	exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
 VALUES($1,'corrected','r10008','correction','corrected',2,'','{}','blob','blob',true)`, org)
	exec(`UPDATE records SET current_version_id='corrected' WHERE organization=$1 AND id='r10008'`, org)
	exec("ANALYZE")

	batch := make([]retrieval.DocumentProjection, 0, 500)
	for i := 1; i <= sparseMatches+newerNoise; i++ {
		lang := "fr"
		if i <= sparseMatches {
			lang = "en"
		}
		v := content.Version{
			ID: fmt.Sprintf("v%05d", i), RecordID: fmt.Sprintf("r%05d", i),
			Extensions: content.Extensions{content.CommonMetadataNamespace: {Data: map[string]any{"language": lang}}},
		}
		if i > 8 {
			date := at.Add(time.Duration(i/2) * time.Microsecond)
			v.AcceptedAt = &date
		}
		batch = append(batch, retrieval.DocumentProjection{Namespace: "articles", Version: v})
		if len(batch) == cap(batch) || i == sparseMatches+newerNoise {
			if err := index.PublishDocuments(ctx, g, org, cid, batch); err != nil {
				b.Fatal(err)
			}
			batch = batch[:0]
		}
	}

	counter := &browseQueryCounter{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer observed.Close()
	index.Visibility = &VisibilityStore{Pool: observed}
	records := RecordStore{Pool: observed}
	scope := corpus.Scope{Organization: org, Corpora: []string{cid}, Actions: []string{"content:read"}, VisibilityMode: visibility.Enforce}
	handlers := make(map[string]http.Handler)
	for name, store := range map[string]content.RecordCatalog{
		"Postgres": records,
		"Weaviate": content.RoutedCatalog{RecordCatalog: records, Index: index, Fence: records},
	} {
		h, err := httpapi.New(Store{Pool: observed}, content.Service{Catalog: store}, retrieval.Service{Routing: ProjectionStore{Pool: observed}},
			uploads.Service{}, map[string]corpus.Scope{token: scope}, []byte("catalog-fixture-cursor-secret"))
		if err != nil {
			b.Fatal(err)
		}
		handlers[name] = h
	}
	type page struct {
		Items []struct {
			ID string `json:"record_id"`
		} `json:"items"`
		Code   string `json:"code"`
		Cursor string `json:"next_page_cursor"`
	}
	get := func(handler http.Handler, cursor string, values ...string) (*page, int, error) {
		metadata, _ := json.Marshal([]map[string]any{{"field": "metadata.language", "any_of": values}})
		query := url.Values{"corpus_id": {cid}, "order": {"accepted_at_desc"}, "limit": {fmt.Sprint(pageSize)}, "metadata": {string(metadata)}}
		if cursor != "" {
			query.Set("page_cursor", cursor)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v0/records?"+query.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Quivr-Actor", "38e61a6d8a6f4849aca7b0f7dd7880d6")
		req.Header.Set("X-Quivr-Principals", "user:reader")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		returned := &page{}
		return returned, rec.Code, json.Unmarshal(rec.Body.Bytes(), returned)
	}

	// A broad EAV result behind the bounded ordered window witnesses the cap.
	counter.queries.Store(0)
	before, status, err := get(handlers["Postgres"], "", "en")
	baselineRefusalQueries := counter.queries.Load()
	if err != nil || status != 422 || before.Code != "filter_too_broad" {
		b.Fatalf("sparse filter should exceed both legacy allowances: status=%d response=%+v err=%v", status, before, err)
	}
	b.Logf("sparse PostgreSQL refusal: %d statements", baselineRefusalQueries)
	wantID := sparseMatches - 3
	pages := 0
	var cursor string
	counter.queries.Store(0)
	for {
		result, status, err := get(handlers["Weaviate"], cursor, "en")
		if err != nil || status != 200 || pages > sparseMatches/pageSize+1 {
			b.Fatalf("sparse traversal page %d: status=%d response=%+v err=%v", pages, status, result, err)
		}
		pages++
		for _, r := range result.Items {
			if want := fmt.Sprintf("r%05d", wantID); r.ID != want {
				b.Fatalf("sparse traversal page %d: got %s, want %s", pages, r.ID, want)
			}
			wantID--
		}
		cursor = result.Cursor
		if cursor == "" {
			break
		}
	}
	if wantID != 0 {
		b.Fatalf("traversal stopped %d records before the end", wantID)
	}
	b.Logf("sparse browse: %d records in %d pages, %d PostgreSQL statements", sparseMatches-3, pages, counter.queries.Load())
	for _, path := range []string{"Postgres", "Weaviate"} {
		b.Run(path+"/DenseFirstPage", func(b *testing.B) {
			result, status, err := get(handlers[path], "", "en", "fr")
			if err != nil || status != 200 || len(result.Items) != pageSize || result.Items[0].ID != "r26410" {
				b.Fatalf("warmup: response=%+v status=%d err=%v", result, status, err)
			}
			counter.queries.Store(0)
			for b.Loop() {
				result, status, err := get(handlers[path], "", "en", "fr")
				if err != nil || status != 200 || len(result.Items) != pageSize {
					b.Fatalf("dense page: status=%d size=%d err=%v", status, len(result.Items), err)
				}
			}
			b.ReportMetric(float64(counter.queries.Load())/float64(b.N), "pg_queries/op")
		})
	}
}

type browseQueryCounter struct{ hybridLeanQueryCounter }

func (*browseQueryCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (c *browseQueryCounter) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
	c.queries.Add(1)
}

func (*browseQueryCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}
