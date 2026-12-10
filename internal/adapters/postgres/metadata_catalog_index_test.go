package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/The-Vibe-Company/quivr/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Owns selective-page access paths; tiny pagination fixtures cannot catch a
// rare match forcing an ordered walk of the entire corpus. No latency assertion.
func TestMetadataCatalogIndexedPageWork(t *testing.T) {
	// The indexed-page work assertions use the real catalog read budget.
	// Avoid competing bulk loads while this test measures access paths.
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	seedQueueCorpus(t, ctx, pool, "example")
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT 'example','r'||lpad(i::text,6,'0'),'corpus','example',i::text,'v'||i FROM generate_series(1,24000) i`)
	exec(`INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
 SELECT organization,id,'text',record_key,current_version_id,1,'','{}' FROM records`)
	exec(`UPDATE records SET current_accepted_at='2026-10-01'::timestamptz+record_key::int*interval '1 second'`)
	exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT organization,current_version_id,'generation',jsonb_build_object('rare',record_key::int%1000=0,
 'one',record_key::int%100=0,'ten',record_key::int%10=0,'half',record_key::int%2=0,'same',record_key::int%2=0,'repeated',record_key::int%200=0,
 'tags',CASE WHEN record_key::int%1000=0 THEN '["rare","rare"]'::jsonb ELSE '["common"]'::jsonb END,
 'date',CASE WHEN record_key::int%1000=0 THEN '2026-10-02T00:00:00.000Z' ELSE '2026-10-01T00:00:00.000Z' END) FROM records`)
	// Bulk-load both derived representations for the access-path fixture.
	// The bootstrap owner below exercises publication and interrupted backfill.
	exec(`INSERT INTO projection_metadata_filter_values
 (organization,corpus_id,generation_id,version_id,field,value,date_epoch_ms)
 SELECT DISTINCT pm.organization,'corpus',pm.generation_id,pm.version_id,entry.key,member.value,
 CASE WHEN entry.key='date' THEN CASE WHEN member.value='"2026-10-02T00:00:00.000Z"'::jsonb
 THEN 1790899200000::bigint ELSE 1790812800000::bigint END END
 FROM projection_metadata pm CROSS JOIN LATERAL jsonb_each(pm.data) entry
 CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(entry.value)='array'
 THEN entry.value ELSE jsonb_build_array(entry.value) END) member`)
	exec(`INSERT INTO facet_scopes(organization,corpus_id,generation_id) VALUES ('example','corpus','generation')`)
	exec(`INSERT INTO facet_fields(scope_id,field_id,field)
 SELECT s.scope_id,row_number() OVER (ORDER BY f.field),f.field FROM facet_scopes s
 CROSS JOIN (SELECT DISTINCT field FROM projection_metadata_filter_values) f`)
	exec(`INSERT INTO facet_values(scope_id,field_id,val_id,value,date_epoch_ms)
 SELECT f.scope_id,f.field_id,row_number() OVER (PARTITION BY f.field_id ORDER BY d.value),d.value,d.date_epoch_ms
 FROM facet_fields f JOIN (SELECT DISTINCT field,value,date_epoch_ms FROM projection_metadata_filter_values) d USING (field)`)
	exec(`INSERT INTO facet_versions(scope_id,version_id)
 SELECT s.scope_id,m.version_id FROM facet_scopes s JOIN projection_metadata m USING (organization,generation_id)`)
	exec(`INSERT INTO facet_postings(scope_id,field_id,val_id,version_int)
 SELECT f.scope_id,f.field_id,d.val_id,v.version_int FROM projection_metadata_filter_values e
 JOIN facet_scopes s USING (organization,corpus_id,generation_id)
 JOIN facet_fields f USING (scope_id,field) JOIN facet_values d USING (scope_id,field_id,value)
 JOIN facet_versions v ON (v.scope_id,v.version_id)=(s.scope_id,e.version_id)
 ORDER BY f.scope_id,f.field_id,d.val_id,v.version_int`)
	exec(`UPDATE projection_metadata SET filter_indexed=true,compact_indexed=true`)
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	// Missing scope statistics must not let a selective page scan a whole
	// metadata generation. Pin that adverse estimate instead of depending on
	// ANALYZE's random sample to expose the optimizer's uncorrelated subplan.
	exec(`ALTER TABLE projection_metadata ALTER COLUMN organization SET STATISTICS 0`)
	exec(`ALTER TABLE projection_metadata ALTER COLUMN generation_id SET STATISTICS 0`)
	exec(`ANALYZE records, accepted_revisions, projection_metadata, projection_metadata_filter_values,
 facet_scopes, facet_fields, facet_values, facet_versions, facet_postings`)
	trace := &metadataPageTrace{}
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = trace
	observed, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer observed.Close()
	store := RecordStore{Pool: observed}
	for _, order := range []content.RecordOrder{content.RecordIDOrder, content.AcceptedAtDesc} {
		for _, field := range []string{"rare", "date", "tags", "one", "ten", "half", "common-first", "repeated"} {
			t.Run(fmt.Sprintf("%s/%s", order, field), func(t *testing.T) {
				f := corpus.TypedFilter{MetadataFilter: corpus.MetadataFilter{Field: field, AnyOf: []any{true}}, Type: "boolean"}
				want, limit := 1000, 5
				if order == content.AcceptedAtDesc {
					want = 24000
				}
				if field == "date" {
					f = corpus.TypedFilter{MetadataFilter: corpus.MetadataFilter{Field: "date", Gte: "2026-10-02T00:00:00.000Z", Lte: "2026-10-02T00:00:00.000Z"}, Type: "datetime"}
				}
				if field == "tags" {
					f = corpus.TypedFilter{MetadataFilter: corpus.MetadataFilter{Field: "tags", AnyOf: []any{"rare", "rare"}}, Type: "string_array"}
				}
				if field == "repeated" {
					f.AnyOf = make([]any, 50)
					for i := range f.AnyOf {
						f.AnyOf[i] = true
					}
					limit = 50
					if order == content.RecordIDOrder {
						want = 200
					}
				}
				if field == "one" || field == "ten" || field == "half" {
					limit = 101
					if order == content.RecordIDOrder {
						want = map[string]int{"one": 100, "ten": 10, "half": 2}[field]
					}
				}
				filters := []corpus.TypedFilter{f}
				if field == "common-first" {
					filters = []corpus.TypedFilter{{MetadataFilter: corpus.MetadataFilter{Field: "half", AnyOf: []any{true}}, Type: "boolean"}, {MetadataFilter: corpus.MetadataFilter{Field: "rare", AnyOf: []any{true}}, Type: "boolean"}}
				}
				q := content.RecordQuery{CorpusIDs: []string{"corpus"}, Metadata: []corpus.MetadataFilter{{Field: "requested"}}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "generation", Filters: filters}}, Order: order, Limit: limit}
				for _, deep := range []bool{false, true} {
					*trace = metadataPageTrace{}
					got, err := store.Records(ctx, "example", "corpus", q)
					if err != nil || len(got) != limit {
						t.Fatalf("deep=%t got %d records: %v", deep, len(got), err)
					}
					step := 1000
					if field == "repeated" {
						step = 200
					}
					if field == "one" || field == "ten" || field == "half" {
						step = map[string]int{"one": 100, "ten": 10, "half": 2}[field]
					}
					if order == content.AcceptedAtDesc {
						step = -step
					}
					start := want
					if deep {
						start += step * limit
					}
					for i, row := range got {
						expected := fmt.Sprintf("r%06d", start+step*i)
						if row.ID != expected {
							t.Fatalf("deep=%t item %d: %s, want %s", deep, i, row.ID, expected)
						}
					}
					if deep && got[0].ID == q.AfterID {
						t.Fatal("cursor repeated its record")
					}
					if trace.unbatchedTimeouts != 1 || trace.batches < 1 {
						t.Fatalf("expected one setup timeout and batched data reads, got %d standalone timeouts and %d read batches", trace.unbatchedTimeouts, trace.batches)
					}
					indexed := false
					for _, query := range trace.queries {
						if deep && strings.Contains(query.sql, "FROM pg_index") {
							t.Fatal("warm catalog page checked pg_index")
						}
						if !strings.HasPrefix(query.sql, "WITH ") && !strings.HasPrefix(query.sql, "SELECT ") {
							continue
						}
						var raw []byte
						if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query.sql, query.args...).Scan(&raw); err != nil {
							t.Fatal(err)
						}
						var plans []struct{ Plan map[string]any }
						if err := json.Unmarshal(raw, &plans); err != nil {
							t.Fatal(err)
						}
						var visit func(map[string]any)
						visit = func(n map[string]any) {
							if n["Index Name"] == "facet_postings_pkey" || n["Index Name"] == "facet_postings_by_version" {
								indexed = true
								if n["Actual Rows"].(float64) > 10001 {
									t.Fatalf("unbounded metadata anchor: %s", raw)
								}
							}
							if n["Relation Name"] == "facet_postings" {
								kind, _ := n["Node Type"].(string)
								if kind == "Seq Scan" {
									t.Fatalf("compact posting probe scanned the relation: %s", raw)
								}
								if strings.Contains(kind, "Index") {
									indexed = true
								}
							}
							if n["Relation Name"] == "records" {
								work := n["Actual Rows"].(float64)
								if removed, ok := n["Rows Removed by Filter"].(float64); ok {
									work += removed
								}
								if work > 16384 {
									t.Fatalf("unbounded record walk: %s", raw)
								}
							}
							if n["Relation Name"] == "projection_metadata" {
								work := n["Actual Rows"].(float64)
								if removed, ok := n["Rows Removed by Filter"].(float64); ok {
									work += removed
								}
								if work > 1 {
									t.Fatalf("metadata lookup read beyond its pinned version: %s", raw)
								}
							}
							children, _ := n["Plans"].([]any)
							for _, child := range children {
								visit(child.(map[string]any))
							}
						}
						visit(plans[0].Plan)
					}
					if (field == "rare" || field == "date" || field == "tags" || field == "common-first") && !indexed {
						t.Fatal("selective metadata page never used its scoped value/date index")
					}
					last := got[len(got)-1]
					q.AfterID = last.ID
					q.AfterAcceptedAt = last.CurrentAcceptedAt
				}
			})
		}
	}
	t.Run("date-equality-with-broad-range", func(t *testing.T) {
		f := corpus.TypedFilter{MetadataFilter: corpus.MetadataFilter{Field: "date", AnyOf: []any{"2026-10-02T00:00:00.000Z"}, Gte: "2026-10-01T00:00:00.000Z"}, Type: "datetime"}
		got, err := store.Records(ctx, "example", "corpus", content.RecordQuery{Metadata: []corpus.MetadataFilter{f.MetadataFilter}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "generation", Filters: []corpus.TypedFilter{f}}}, Limit: 101})
		if err != nil || len(got) != 24 {
			t.Fatalf("selective date equality lost behind its broad range: %v, %v", got, err)
		}
		for i, row := range got {
			if want := fmt.Sprintf("r%06d", (i+1)*1000); row.ID != want {
				t.Fatalf("date intersection item %d: %s, want %s", i, row.ID, want)
			}
		}
	})
	t.Run("incomplete-intersection", func(t *testing.T) {
		filters := []corpus.TypedFilter{{MetadataFilter: corpus.MetadataFilter{Field: "half", AnyOf: []any{true}}, Type: "boolean"}, {MetadataFilter: corpus.MetadataFilter{Field: "same", AnyOf: []any{false}}, Type: "boolean"}}
		got, err := store.Records(ctx, "example", "corpus", content.RecordQuery{CorpusIDs: []string{"corpus"}, Metadata: []corpus.MetadataFilter{{Field: "requested"}}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "generation", Filters: filters}}, Limit: 5})
		if !errors.Is(err, publicerr.FilterTooBroad) || got != nil {
			t.Fatalf("incomplete intersection returned a misleading page: %v, %v", got, err)
		}
		canceled, stop := context.WithCancel(ctx)
		stop()
		_, err = store.Records(canceled, "example", "corpus", content.RecordQuery{Metadata: []corpus.MetadataFilter{{Field: "requested"}}, Limit: 5})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("caller cancellation became capacity refusal: %v", err)
		}
	})
}

// Owns historical bootstrap, interrupted source locking, replacement and delete.
// Keep the old-schema fixture small and run it without competing bulk loads:
// catalog reads use the production deadline. TestMetadataCatalogIndexedPageWork
// covers large pages.
func TestMetadataCatalogIndexBootstrap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := queueWorkPool(t, ctx)
	old := fstest.MapFS{}
	names, err := fs.ReadDir(migrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name.Name() == "20261010T1200Z_metadata_catalog_index.sql" || strings.HasSuffix(name.Name(), "_compact_facet_postings.sql") {
			continue
		}
		raw, err := fs.ReadFile(migrations.Files, name.Name())
		if err != nil {
			t.Fatal(err)
		}
		old[name.Name()] = &fstest.MapFile{Data: raw}
	}
	if err := MigrateFS(ctx, pool, old); err != nil {
		t.Fatal(err)
	}
	seedQueueCorpus(t, ctx, pool, "example")
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT 'example','r'||lpad(i::text,6,'0'),'corpus','example',i::text,'v'||i FROM (VALUES (1),(599),(600)) AS fixture(i)`)
	exec(`INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
 SELECT organization,id,'text',record_key,current_version_id,1,'','{}' FROM records`)
	exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT organization,current_version_id,'generation',jsonb_build_object('kind',CASE WHEN record_key='600' THEN 'rare' ELSE 'common' END,'tags','["old","old"]'::jsonb,'rank',2,'urgent',true,'date','2026-10-01T00:00:00.000Z') FROM records`)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	store := RecordStore{Pool: pool}
	read := func(field, typ string, value any, want string) {
		t.Helper()
		f := corpus.TypedFilter{MetadataFilter: corpus.MetadataFilter{Field: field, AnyOf: []any{value}}, Type: typ}
		q := content.RecordQuery{Metadata: []corpus.MetadataFilter{f.MetadataFilter}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "generation", Filters: []corpus.TypedFilter{f}}}, Limit: 1}
		got, err := store.Records(ctx, "example", "corpus", q)
		if err != nil || len(got) != 1 || got[0].ID != want {
			t.Fatalf("bootstrap page %s: %v, %v; want %s", field, got, err, want)
		}
	}
	read("kind", "string", "rare", "r000600") // no derived entries yet; no silent omission
	dates := content.RecordQuery{Metadata: []corpus.MetadataFilter{{Field: "date"}}, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "generation", Filters: []corpus.TypedFilter{{MetadataFilter: corpus.MetadataFilter{Field: "date", Gte: "2026-10-01T00:00:00.000Z"}, Type: "datetime"}}}}, Limit: 1}
	if got, err := store.Records(ctx, "example", "corpus", dates); !errors.Is(err, publicerr.ContentUnavailable) || len(got) != 0 {
		t.Fatalf("uninstalled date helper must stay transient: %v, %v", got, err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	read("kind", "string", "rare", "r000600")
	// Simulate a process stopping between committed bootstrap batches. A locked
	// source is skipped while another pending source makes progress.
	exec(`DELETE FROM projection_metadata_filter_values WHERE version_id IN ('v599','v600'); UPDATE projection_metadata SET filter_indexed=false,compact_indexed=false WHERE version_id IN ('v599','v600')`)
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err = writer.Exec(ctx, `SELECT FROM projection_metadata WHERE version_id='v600' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureIndexes(ctx, pool); !errors.Is(err, ErrIndexBusy) {
		t.Fatalf("locked bootstrap source was lost: %v", err)
	}
	read("kind", "string", "rare", "r000600")
	// The locked source has no derived values yet. A date page must still use
	// its source metadata while publication/backfill has not indexed it.
	dates.AfterID = "r000599"
	if got, err := store.Records(ctx, "example", "corpus", dates); err != nil || len(got) != 1 || got[0].ID != "r000600" {
		t.Fatalf("unindexed date source was omitted: %v, %v", got, err)
	}
	if _, err = writer.Exec(ctx, `UPDATE projection_metadata SET data='{"kind":"replacement","tags":["updated","updated"],"rank":2,"urgent":true,"date":"-0001-12-31T23:00:00.000Z"}' WHERE version_id='v600'`); err != nil {
		t.Fatal(err)
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM projection_metadata WHERE version_id='v599'`)
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	read("kind", "string", "replacement", "r000600")
	read("tags", "string_array", "updated", "r000600")
	var pending, obsoleteLegacy, obsoleteCompact int
	if err := pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM projection_metadata WHERE NOT filter_indexed OR NOT compact_indexed),
 (SELECT count(*) FROM projection_metadata_filter_values
  WHERE version_id='v599' OR (version_id='v600' AND value='"old"'::jsonb)),
 (SELECT count(*) FROM facet_postings p JOIN facet_values d USING (scope_id,field_id,val_id)
  JOIN facet_versions v USING (scope_id,version_int)
  WHERE v.version_id='v599' OR (v.version_id='v600' AND d.value='"old"'::jsonb))`).
		Scan(&pending, &obsoleteLegacy, &obsoleteCompact); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || obsoleteLegacy != 0 || obsoleteCompact != 0 {
		t.Fatalf("bootstrap revived obsolete entries: pending=%d obsolete legacy=%d compact=%d", pending, obsoleteLegacy, obsoleteCompact)
	}
	for _, tc := range []struct{ source, bound string }{
		{"-0001-12-31T23:00:00.000Z", "0000-01-01T00:00:00+01:00"},
		{"0000-01-01T00:00:00.000Z", "0000-01-01T00:00:00Z"},
		{"10000-01-01T01:00:00.000Z", "9999-12-31T23:00:00-02:00"},
	} {
		if _, err := pool.Exec(ctx, `UPDATE projection_metadata SET data=jsonb_set(data,'{date}',to_jsonb($1::text)) WHERE version_id='v600'`, tc.source); err != nil {
			t.Fatal(err)
		}
		filters := []corpus.MetadataFilter{{Field: "date", Gte: tc.bound, Lte: tc.bound}}
		typed, _, err := corpus.ResolveFilters(filters, []corpus.Field{{Name: "date", Type: "datetime", Roles: []string{"filter"}}})
		if err != nil {
			t.Fatal(err)
		}
		got, err := store.Records(ctx, "example", "corpus", content.RecordQuery{AfterID: "r000512", Metadata: filters, FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "generation", Filters: typed}}, Limit: 1})
		if err != nil || len(got) != 1 || got[0].ID != "r000600" {
			t.Fatalf("UTC boundary %s: %v, %v", tc.bound, got, err)
		}
	}

}

type metadataPageQuery struct {
	sql  string
	args []any
}
type metadataPageTrace struct {
	queries           []metadataPageQuery
	batches           int
	batchSizes        []int
	unbatchedTimeouts int
}

func (s *metadataPageTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "set_config('statement_timeout'") {
		s.unbatchedTimeouts++
	}
	s.queries = append(s.queries, metadataPageQuery{d.SQL, append([]any(nil), d.Args...)})
	return ctx
}
func (*metadataPageTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (s *metadataPageTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	if d.Batch.Len() >= 2 {
		s.batches++
	}
	s.batchSizes = append(s.batchSizes, d.Batch.Len())
	return ctx
}

func (s *metadataPageTrace) TraceBatchQuery(_ context.Context, _ *pgx.Conn, d pgx.TraceBatchQueryData) {
	s.queries = append(s.queries, metadataPageQuery{d.SQL, d.Args})
}

func (*metadataPageTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// TestMetadataCatalogDateEpochCacheAndPipelining verifies:
// 1. Missing projection_metadata_filter_epoch(text) is never cached (false is never cached)
//    so a newly applied migration/index install takes effect immediately on the same pool.
// 2. Cold misses pipeline facetPostingStatus + to_regprocedure in one pgx.Batch (3 statements
//    including set_config, eliminating 1 DB RTT).
// 3. Warm hits on the same pool skip to_regprocedure completely.
// 4. Positive readiness is isolated per *pgxpool.Pool and race-safe under concurrency.
func TestMetadataCatalogDateEpochCacheAndPipelining(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	seedFixture := func(t *testing.T, pool *pgxpool.Pool) {
		t.Helper()
		seedQueueCorpus(t, ctx, pool, "example")
		for _, sql := range []string{
			`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 VALUES ('example','r000001','corpus','example','1','v1'),('example','r000002','corpus','example','2','v2')`,
			`INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
 SELECT organization,id,'text',record_key,current_version_id,1,'','{}' FROM records`,
			`INSERT INTO projection_metadata(organization,version_id,generation_id,data) VALUES
 ('example','v1','generation','{"date":"2026-10-01T00:00:00.000Z"}'),
 ('example','v2','generation','{"date":"2026-10-02T00:00:00.000Z"}')`,
		} {
			if _, err := pool.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
	}

	dateFilter := corpus.TypedFilter{
		MetadataFilter: corpus.MetadataFilter{Field: "date", Gte: "2026-10-02T00:00:00.000Z", Lte: "2026-10-02T00:00:00.000Z"},
		Type:           "datetime",
	}
	dateQuery := content.RecordQuery{
		CorpusIDs:    []string{"corpus"},
		Metadata:     []corpus.MetadataFilter{dateFilter.MetadataFilter},
		FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus", GenerationID: "generation", Filters: []corpus.TypedFilter{dateFilter}}},
		Limit:        10,
	}

	countEpochProbes := func(tr *metadataPageTrace) int {
		n := 0
		for _, q := range tr.queries {
			if strings.Contains(q.sql, "projection_metadata_filter_epoch(text)") {
				n++
			}
		}
		return n
	}

	// Pool A starts at MigratedAdapterPool without EnsureIndexes (no date epoch helper yet).
	poolA := MigratedAdapterPool(t, ctx)
	seedFixture(t, poolA)
	traceA := &metadataPageTrace{}
	cfgA := poolA.Config()
	cfgA.ConnConfig.Tracer = traceA
	observedA, err := pgxpool.NewWithConfig(ctx, cfgA)
	if err != nil {
		t.Fatal(err)
	}
	defer observedA.Close()
	storeA := RecordStore{Pool: observedA}

	// 1. Two consecutive calls before EnsureIndexes: must never cache false, and each
	// cold miss pipelines facetPostingStatus + to_regprocedure in one 3-statement batch.
	for attempt := 1; attempt <= 2; attempt++ {
		*traceA = metadataPageTrace{}
		got, err := storeA.Records(ctx, "example", "corpus", dateQuery)
		if !errors.Is(err, publicerr.ContentUnavailable) || len(got) != 0 {
			t.Fatalf("attempt %d before EnsureIndexes: got %v, %v; want ContentUnavailable", attempt, got, err)
		}
		if dateEpochReadyCached(observedA) {
			t.Fatalf("attempt %d must never cache false readiness", attempt)
		}
		if probes := countEpochProbes(traceA); probes != 1 {
			t.Fatalf("attempt %d epoch probes = %d, want 1", attempt, probes)
		}
		if len(traceA.batchSizes) != 1 || traceA.batchSizes[0] != 3 {
			t.Fatalf("attempt %d cold-miss batch sizes = %v, want [3] (set_config + facetPostingStatus + to_regprocedure)", attempt, traceA.batchSizes)
		}
	}

	// 2. Install indexes/helper on the live DB; the very next call on the SAME pool must
	// pick it up immediately via 1 pipelined cold-miss batch and cache positive readiness.
	if err := EnsureIndexes(ctx, poolA); err != nil {
		t.Fatal(err)
	}
	*traceA = metadataPageTrace{}
	gotCold, err := storeA.Records(ctx, "example", "corpus", dateQuery)
	if err != nil || len(gotCold) != 1 || gotCold[0].ID != "r000002" {
		t.Fatalf("cold call after EnsureIndexes: got %v, %v; want [r000002]", gotCold, err)
	}
	if !dateEpochReadyCached(observedA) {
		t.Fatal("positive readiness was not cached after cold hit")
	}
	if probes := countEpochProbes(traceA); probes != 1 {
		t.Fatalf("cold hit epoch probes = %d, want 1", probes)
	}
	if len(traceA.batchSizes) < 2 || traceA.batchSizes[0] != 3 {
		t.Fatalf("cold hit first batch sizes = %v, want first batch len 3 (pipelined)", traceA.batchSizes)
	}

	// 3. Warm call on the same pool must skip to_regprocedure completely.
	*traceA = metadataPageTrace{}
	gotWarm, err := storeA.Records(ctx, "example", "corpus", dateQuery)
	if err != nil || len(gotWarm) != 1 || gotWarm[0].ID != "r000002" {
		t.Fatalf("warm call: got %v, %v; want [r000002]", gotWarm, err)
	}
	if probes := countEpochProbes(traceA); probes != 0 {
		t.Fatalf("warm hit executed %d epoch probes, want 0", probes)
	}
	if len(traceA.batchSizes) < 2 || traceA.batchSizes[0] != 2 {
		t.Fatalf("warm hit batch sizes = %v, want first batch len 2 (set_config + facetPostingStatus only)", traceA.batchSizes)
	}

	// 4. Pool isolation: positive cache on observedA must not leak to a separate unmigrated pool.
	poolB := MigratedAdapterPool(t, ctx)
	seedFixture(t, poolB)
	if dateEpochReadyCached(poolB) {
		t.Fatal("positive readiness leaked across pools")
	}
	if got, err := (RecordStore{Pool: poolB}).Records(ctx, "example", "corpus", dateQuery); !errors.Is(err, publicerr.ContentUnavailable) || len(got) != 0 {
		t.Fatalf("separate unmigrated pool: got %v, %v; want ContentUnavailable", got, err)
	}

	// 5. Concurrent cold-to-warm transition under -race on a fresh pool pointing to poolA.
	cfgC := poolA.Config()
	cfgC.MaxConns = 4
	observedC, err := pgxpool.NewWithConfig(ctx, cfgC)
	if err != nil {
		t.Fatal(err)
	}
	defer observedC.Close()
	storeC := RecordStore{Pool: observedC}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := storeC.Records(ctx, "example", "corpus", dateQuery)
			if err != nil {
				errs <- err
				return
			}
			if len(got) != 1 || got[0].ID != "r000002" {
				errs <- fmt.Errorf("unexpected records: %+v", got)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if !dateEpochReadyCached(observedC) {
		t.Fatal("concurrent cold-to-warm transition did not cache positive readiness")
	}
}

type metadataBenchTrace struct {
	queryRTTs   atomic.Int64
	batchRTTs   atomic.Int64
	epochProbes atomic.Int64
}

func (tr *metadataBenchTrace) reset() {
	tr.queryRTTs.Store(0)
	tr.batchRTTs.Store(0)
	tr.epochProbes.Store(0)
}

func (tr *metadataBenchTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	tr.queryRTTs.Add(1)
	if strings.Contains(d.SQL, "projection_metadata_filter_epoch(text)") {
		tr.epochProbes.Add(1)
	}
	return ctx
}

func (*metadataBenchTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *metadataBenchTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	tr.batchRTTs.Add(1)
	return ctx
}

func (tr *metadataBenchTrace) TraceBatchQuery(_ context.Context, _ *pgx.Conn, d pgx.TraceBatchQueryData) {
	if strings.Contains(d.SQL, "projection_metadata_filter_epoch(text)") {
		tr.epochProbes.Add(1)
	}
}

func (*metadataBenchTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func BenchmarkMetadataCatalogDateBrowse(b *testing.B) {
	ctx := context.Background()
	pool := MigratedAdapterPool(b, ctx)
	for _, corpusID := range []string{"corpus-a", "corpus-b"} {
		if _, err := pool.Exec(ctx, `INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
 VALUES ('example',$1,$1,'',$1,'{}') ON CONFLICT DO NOTHING`, corpusID); err != nil {
			b.Fatal(err)
		}
	}
	for _, sql := range []string{
		`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT 'example',c||'-r'||lpad(i::text,5,'0'),c,'example',i::text,c||'-v'||i
 FROM (VALUES ('corpus-a'),('corpus-b')) AS corpora(c), generate_series(1,1000) i`,
		`INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
 SELECT organization,id,'text',record_key,current_version_id,1,'','{}' FROM records`,
		`UPDATE records SET current_accepted_at='2026-10-01'::timestamptz+record_key::int*interval '1 second'`,
		`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT organization,current_version_id,corpus_id||'-gen',jsonb_build_object(
   'date',CASE WHEN record_key::int%20=0 THEN '2026-10-02T00:00:00.000Z' ELSE '2026-10-01T00:00:00.000Z' END
 ) FROM records`,
		`INSERT INTO projection_metadata_filter_values(organization,corpus_id,generation_id,version_id,field,value,date_epoch_ms)
 SELECT pm.organization,r.corpus_id,pm.generation_id,pm.version_id,'date',pm.data->'date',
 CASE WHEN pm.data->>'date'='2026-10-02T00:00:00.000Z' THEN 1790899200000::bigint ELSE 1790812800000::bigint END
 FROM projection_metadata pm JOIN records r ON r.organization=pm.organization AND r.current_version_id=pm.version_id`,
		`INSERT INTO facet_scopes(organization,corpus_id,generation_id) VALUES ('example','corpus-a','corpus-a-gen'),('example','corpus-b','corpus-b-gen')`,
		`INSERT INTO facet_fields(scope_id,field_id,field) SELECT scope_id,1,'date' FROM facet_scopes`,
		`INSERT INTO facet_values(scope_id,field_id,val_id,value,date_epoch_ms)
 SELECT f.scope_id,f.field_id,row_number() OVER (PARTITION BY f.scope_id ORDER BY d.value),d.value,d.date_epoch_ms
 FROM facet_fields f JOIN facet_scopes s USING (scope_id)
 JOIN (SELECT DISTINCT corpus_id,value,date_epoch_ms FROM projection_metadata_filter_values) d USING (corpus_id)`,
		`INSERT INTO facet_versions(scope_id,version_id)
 SELECT s.scope_id,m.version_id FROM facet_scopes s JOIN projection_metadata m USING (organization,generation_id)`,
		`INSERT INTO facet_postings(scope_id,field_id,val_id,version_int)
 SELECT f.scope_id,f.field_id,d.val_id,v.version_int FROM projection_metadata_filter_values e
 JOIN facet_scopes s USING (organization,corpus_id,generation_id)
 JOIN facet_fields f USING (scope_id,field) JOIN facet_values d USING (scope_id,field_id,value)
 JOIN facet_versions v ON (v.scope_id,v.version_id)=(s.scope_id,e.version_id)`,
		`UPDATE projection_metadata SET filter_indexed=true,compact_indexed=true`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			b.Fatal(err)
		}
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		b.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE records, projection_metadata, facet_scopes, facet_fields, facet_values, facet_versions, facet_postings`); err != nil {
		b.Fatal(err)
	}
	dateFilter := corpus.TypedFilter{
		MetadataFilter: corpus.MetadataFilter{Field: "date", Gte: "2026-10-02T00:00:00.000Z", Lte: "2026-10-02T00:00:00.000Z"},
		Type:           "datetime",
	}
	singleQ := content.RecordQuery{
		CorpusIDs:    []string{"corpus-a"},
		Metadata:     []corpus.MetadataFilter{dateFilter.MetadataFilter},
		FilterRoutes: []content.CatalogFilterRoute{{CorpusID: "corpus-a", GenerationID: "corpus-a-gen", Filters: []corpus.TypedFilter{dateFilter}}},
		Order:        content.RecordIDOrder,
		Limit:        20,
	}
	twoCorporaQ := content.RecordQuery{
		CorpusIDs: []string{"corpus-a", "corpus-b"},
		Metadata:  []corpus.MetadataFilter{dateFilter.MetadataFilter},
		FilterRoutes: []content.CatalogFilterRoute{
			{CorpusID: "corpus-a", GenerationID: "corpus-a-gen", Filters: []corpus.TypedFilter{dateFilter}},
			{CorpusID: "corpus-b", GenerationID: "corpus-b-gen", Filters: []corpus.TypedFilter{dateFilter}},
		},
		Order: content.RecordIDOrder,
		Limit: 20,
	}

	runBench := func(b *testing.B, q content.RecordQuery, cold bool) {
		trace := &metadataBenchTrace{}
		cfg := pool.Config()
		cfg.ConnConfig.Tracer = trace
		observed, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(observed.Close)
		store := RecordStore{Pool: observed}
		// Warmup (populates statement cache and positive readiness cache).
		got, err := store.Records(ctx, "example", q.CorpusIDs[0], q)
		if err != nil || len(got) != 20 {
			b.Fatalf("warmup Records: %d, %v", len(got), err)
		}
		trace.reset()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if cold {
				b.StopTimer()
				dateEpochReadiness.Lock()
				delete(dateEpochReadiness.ready, observed)
				dateEpochReadiness.Unlock()
				b.StartTimer()
			}
			got, err := store.Records(ctx, "example", q.CorpusIDs[0], q)
			if err != nil || len(got) != 20 {
				b.Fatalf("Records: %d, %v", len(got), err)
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(trace.batchRTTs.Load())/float64(b.N), "batches/op")
		b.ReportMetric(float64(trace.queryRTTs.Load()+trace.batchRTTs.Load())/float64(b.N), "rtts/op")
		b.ReportMetric(float64(trace.epochProbes.Load())/float64(b.N), "epoch-probes/op")
	}

	b.Run("single_corpus_cold", func(b *testing.B) { runBench(b, singleQ, true) })
	b.Run("single_corpus_warm", func(b *testing.B) { runBench(b, singleQ, false) })
	b.Run("two_corpora_warm", func(b *testing.B) { runBench(b, twoCorporaQ, false) })
}
