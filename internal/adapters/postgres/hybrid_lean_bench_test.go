package postgres

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Count pgx query executions, including transaction control and planner
// settings. Connection setup and implicit statement preparation are excluded.
type hybridLeanQueryCounter struct{ queries atomic.Int64 }

func (c *hybridLeanQueryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.queries.Add(1)
	return ctx
}

func (*hybridLeanQueryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// BenchmarkHybridLeanCatalog measures warm reads on a disposable database.
// QUIVR_ADAPTER_CONFIG points to a local PostgreSQL login with CREATEDB.
// The existing exact facet paths read the same ready corpus as the catalog.
func BenchmarkHybridLeanCatalog(b *testing.B) {
	const (
		org         = "hybrid-lean-benchmark"
		corpusID    = "corpus"
		generation  = "generation"
		recordCount = 10000
		pageSize    = 25
	)
	ctx := visibility.WithPrincipals(b.Context(), []string{"reader"})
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
	exec(`INSERT INTO visibility_grants (organization,corpus_id,source_namespace,visibility,allowed_principals)
VALUES ($1,$2,'articles','public','{}')`, org, corpusID)
	exec(`INSERT INTO records (organization,id,corpus_id,namespace,record_key,current_version_id,record_acl)
SELECT $1,'r'||i,$2,'articles',i::text,'v'||i,
       CASE WHEN i%10=1 THEN ARRAY['other'] ELSE NULL END
FROM generate_series(1,$3::int) AS i`, org, corpusID, recordCount)
	exec(`INSERT INTO record_versions (organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
SELECT organization,current_version_id,id,'text',current_version_id,1,'','{}','blob','blob',true
FROM records WHERE organization=$1`, org)
	// The catalog trigger derives this date from ingestion receipts when the
	// current Version changes. Set it separately for this read-only fixture.
	exec(`UPDATE records SET current_accepted_at='2026-01-01T00:00:00Z'::timestamptz+record_key::int*interval '1 second'
WHERE organization=$1`, org)
	// Index maintenance expands this metadata through the production triggers.
	exec(`INSERT INTO projection_metadata (organization,version_id,generation_id,data)
SELECT organization,current_version_id,$2,jsonb_build_object(
       'metadata.language',CASE WHEN record_key::int%2=0 THEN 'en' ELSE 'fr' END,
       'metadata.tags',CASE WHEN record_key::int%100=0 THEN '["rare","common"]'::jsonb ELSE '["common"]'::jsonb END)
FROM records WHERE organization=$1`, org, generation)
	exec("ANALYZE")

	counter := &hybridLeanQueryCounter{}
	cfg := pool.Config().Copy()
	cfg.ConnConfig.Tracer = counter
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		b.Fatal(err)
	}
	defer observed.Close()

	catalog := RecordStore{Pool: observed}
	stats := CorpusStatsStore{Pool: observed}
	route := content.CatalogFilterRoute{CorpusID: corpusID, GenerationID: generation}
	ready, err := filterValuesReady(ctx, pool, org, []content.CatalogFilterRoute{route})
	if err != nil || !ready {
		b.Fatalf("filter values must be ready before timing: ready=%t, err=%v", ready, err)
	}
	unfiltered := content.RecordQuery{
		CorpusIDs:    []string{corpusID},
		FilterRoutes: []content.CatalogFilterRoute{route},
	}
	filter := corpus.MetadataFilter{Field: "metadata.tags", AnyOf: []any{"rare"}}
	route.Filters = []corpus.TypedFilter{{MetadataFilter: filter, Type: "string_array"}}
	filtered := content.RecordQuery{
		CorpusIDs:    unfiltered.CorpusIDs,
		FilterRoutes: []content.CatalogFilterRoute{route},
		Metadata:     []corpus.MetadataFilter{filter},
		Order:        content.AcceptedAtDesc,
		Limit:        pageSize,
	}
	page, err := catalog.Records(ctx, org, corpusID, filtered)
	if err != nil || len(page) != pageSize || page[0].ID != "r10000" || page[0].CurrentAcceptedAt == nil {
		b.Fatalf("expected a dated page starting at r10000, got %d records: %v", len(page), err)
	}
	facetTotal := func(q content.RecordQuery) (int64, error) {
		facets, err := catalog.CountFacets(ctx, org, content.FacetQuery{
			Records: q,
			Fields:  []content.FacetField{{Field: "metadata.language", Type: "string", Limit: 10}},
		})
		var total int64
		for _, facet := range facets {
			for _, bucket := range facet.Buckets {
				total += bucket.Count
			}
		}
		return total, err
	}
	for _, op := range []struct {
		name string
		want int64
		run  func() (int64, error)
	}{
		{"RecordCount", recordCount * 9 / 10, func() (int64, error) {
			result, err := stats.RecordCount(ctx, org, corpusID, unfiltered)
			return result.Count, err
		}},
		{"CountFacets/Unfiltered", recordCount * 9 / 10, func() (int64, error) {
			return facetTotal(unfiltered)
		}},
		{"CountFacets/Filtered", recordCount / 100, func() (int64, error) {
			return facetTotal(filtered)
		}},
		{"Records/Filtered", pageSize, func() (int64, error) {
			page, err := catalog.Records(ctx, org, corpusID, filtered)
			return int64(len(page)), err
		}},
	} {
		b.Run(op.name, func(b *testing.B) {
			if got, err := op.run(); err != nil || got != op.want {
				b.Fatalf("warmup returned %d, want %d: %v", got, op.want, err)
			}
			counter.queries.Store(0)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := op.run(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(counter.queries.Load())/float64(b.N), "pg_queries/op")
		})
	}
}
