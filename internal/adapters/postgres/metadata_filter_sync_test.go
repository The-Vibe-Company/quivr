package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The row-wise synchronization that statement triggers replaced. It stays here
// as the reference the statement triggers must reproduce, and as the installed
// state an upgrade starts from.
const legacyMetadataFilterSync = `
DROP TRIGGER IF EXISTS projection_metadata_filter_mark ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync_update ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync_delete ON projection_metadata;
CREATE OR REPLACE FUNCTION projection_metadata_filter_sync() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    source_corpus text;
    indexes_ready boolean;
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM projection_metadata_filter_values
        WHERE (organization,version_id,generation_id)=(OLD.organization,OLD.version_id,OLD.generation_id);
        RETURN NULL;
    END IF;
    SELECT count(*)=3 INTO indexes_ready FROM pg_index
    WHERE indexrelid IN (to_regclass('projection_metadata_filter_source'),
                        to_regclass('projection_metadata_filter_values_lookup'),
                        to_regclass('projection_metadata_filter_dates_lookup')) AND indisvalid;
    IF NOT indexes_ready THEN
        UPDATE projection_metadata SET filter_indexed=false
        WHERE (organization,version_id,generation_id)=(NEW.organization,NEW.version_id,NEW.generation_id);
        RETURN NULL;
    END IF;
    SELECT corpus_id INTO source_corpus FROM (
        SELECT r.corpus_id FROM accepted_revisions a JOIN records r
            ON (r.organization,r.id)=(a.organization,a.record_id)
            WHERE a.organization=NEW.organization AND a.version_id=NEW.version_id
        UNION ALL
        SELECT r.corpus_id FROM record_versions v JOIN records r
            ON (r.organization,r.id)=(v.organization,v.record_id)
            WHERE v.organization=NEW.organization AND v.id=NEW.version_id
    ) source LIMIT 1;
    DELETE FROM projection_metadata_filter_values
        WHERE (organization,version_id,generation_id)=(NEW.organization,NEW.version_id,NEW.generation_id);
    IF source_corpus IS NOT NULL THEN
        INSERT INTO projection_metadata_filter_values
            (organization,corpus_id,generation_id,version_id,field,value,date_epoch_ms)
        SELECT DISTINCT NEW.organization,source_corpus,NEW.generation_id,NEW.version_id,
            entry.key,member.value,
            CASE WHEN jsonb_typeof(member.value)='string'
                THEN projection_metadata_filter_epoch(member.value #>> '{}') END
        FROM jsonb_each(CASE WHEN jsonb_typeof(NEW.data)='object' THEN NEW.data ELSE '{}'::jsonb END) entry CROSS JOIN LATERAL
            jsonb_array_elements(CASE WHEN jsonb_typeof(entry.value)='array'
                THEN entry.value ELSE jsonb_build_array(entry.value) END) member
        WHERE jsonb_typeof(member.value) IN ('string','number','boolean');
    END IF;
    UPDATE projection_metadata SET filter_indexed=true
        WHERE (organization,version_id,generation_id)=(NEW.organization,NEW.version_id,NEW.generation_id);
    RETURN NULL;
END $$;
CREATE TRIGGER projection_metadata_filter_sync AFTER INSERT OR UPDATE OF data OR DELETE
ON projection_metadata FOR EACH ROW EXECUTE FUNCTION projection_metadata_filter_sync();`

const metadataFilterUpsert = `INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT $1,k.version_id,$2,k.data::jsonb FROM unnest($3::text[],$4::text[]) k(version_id,data) ORDER BY k.version_id
 ON CONFLICT(organization,version_id,generation_id) DO UPDATE SET data=EXCLUDED.data`

// filterFixtureData covers every value kind the derived entries distinguish.
func filterFixtureData(i, salt int) string {
	switch i % 5 {
	case 0:
		return fmt.Sprintf(`{"tags":["a","b","a"],"rank":%d,"urgent":true,"date":"2026-10-01T00:00:00.000Z","gone":null,"nested":{"x":1},"empty":[]}`, i+salt)
	case 1:
		return fmt.Sprintf(`{"kind":"k%d","date":"2026-10-01T05:30:00+05:30","mixed":["x",1.5,false,null,["z"]]}`, (i+salt)%7)
	case 2:
		return fmt.Sprintf(`{"date":"-0001-12-31T23:00:00.000Z","text":"not a date %d","tags":[]}`, salt)
	case 3:
		return fmt.Sprintf(`[%d,"not an object"]`, i+salt)
	default:
		return fmt.Sprintf(`{"kind":"same","rank":%d,"date":"2026-13-45T00:00:00Z"}`, i%3)
	}
}

func filterFixtureIDs(from, to int) []string {
	ids := make([]string, 0, to-from+1)
	for i := from; i <= to; i++ {
		ids = append(ids, fmt.Sprintf("v%03d", i))
	}
	return ids
}

func filterFixtureUpsert(ctx context.Context, tb testing.TB, pool *pgxpool.Pool, ids []string, salt int) {
	tb.Helper()
	data := make([]string, len(ids))
	for i := range ids {
		data[i] = filterFixtureData(i, salt)
	}
	if _, err := pool.Exec(ctx, metadataFilterUpsert, "example", "generation", ids, data); err != nil {
		tb.Fatal(err)
	}
}

// filterFixtureSources gives versions 1..200 an accepted revision and 201..210
// a stored Version only. Version 300 has no source at all.
func filterFixtureSources(ctx context.Context, tb testing.TB, pool *pgxpool.Pool) {
	tb.Helper()
	for _, sql := range []string{
		`INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
 SELECT 'example','r'||i,'corpus','example',i::text,'v'||lpad(i::text,3,'0') FROM generate_series(1,210) i`,
		`INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
 SELECT organization,id,'text',record_key,current_version_id,1,'','{}' FROM records WHERE record_key::int<=200`,
		`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,
 text_blob_id,manifest_blob_id,provenance,baseline_ready,quarantined,processing,enrichment_state)
 SELECT organization,current_version_id,id,'text',current_version_id,1,'1','blob','blob','{}',true,false,'idle','idle'
 FROM records WHERE record_key::int>200`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			tb.Fatal(err)
		}
	}
}

func filterFixturePool(ctx context.Context, tb testing.TB) *pgxpool.Pool {
	tb.Helper()
	pool := queueWorkPool(tb, ctx)
	if err := Migrate(ctx, pool); err != nil {
		tb.Fatal(err)
	}
	seedQueueCorpus(tb, ctx, pool, "example")
	filterFixtureSources(ctx, tb, pool)
	if err := EnsureIndexes(ctx, pool); err != nil {
		tb.Fatal(err)
	}
	return pool
}

func filterSnapshot(ctx context.Context, tb testing.TB, pool *pgxpool.Pool) string {
	tb.Helper()
	var markers, entries string
	if err := pool.QueryRow(ctx, `SELECT
 COALESCE((SELECT string_agg(concat_ws('|',organization,version_id,generation_id,filter_indexed,data),E'\n' ORDER BY organization,version_id,generation_id) FROM projection_metadata),''),
 COALESCE((SELECT string_agg(concat_ws('|',organization,corpus_id,generation_id,version_id,field,value::text,COALESCE(date_epoch_ms::text,'NULL')),E'\n'
  ORDER BY organization,corpus_id,generation_id,version_id,field,value::text) FROM projection_metadata_filter_values),'')`).Scan(&markers, &entries); err != nil {
		tb.Fatal(err)
	}
	return markers + "\n--\n" + entries
}

func useStatementFilterSync(ctx context.Context, tb testing.TB, pool *pgxpool.Pool) {
	tb.Helper()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	defer conn.Release()
	if err := ensureMetadataCatalogSync(ctx, conn.Conn()); err != nil {
		tb.Fatal(err)
	}
}

func filterSyncTriggerOIDs(ctx context.Context, tb testing.TB, pool *pgxpool.Pool) string {
	tb.Helper()
	var oids string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(oid::text,',' ORDER BY tgname),'') FROM pg_trigger
 WHERE tgrelid='projection_metadata'::regclass AND NOT tgisinternal`).Scan(&oids); err != nil {
		tb.Fatal(err)
	}
	return oids
}

// Owns parity of the derived filter entries and pending markers: the same
// writes through the previous row triggers and the statement triggers must
// leave byte-identical state after every step. Facets and catalog pages read
// only these two relations, so equal state is equal answers.
func TestMetadataFilterSyncStatementParity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := filterFixturePool(ctx, t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	steps := []struct {
		name string
		run  func()
	}{
		{"single insert", func() {
			exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data) VALUES('example','v001','generation',$1::jsonb)`, filterFixtureData(0, 0))
		}},
		{"batch upsert of 160 over one existing row", func() { filterFixtureUpsert(ctx, t, pool, filterFixtureIDs(1, 160), 0) }},
		{"upsert changing half and repeating half", func() {
			ids := filterFixtureIDs(1, 160)
			data := make([]string, len(ids))
			for i := range ids {
				data[i] = filterFixtureData(i, 0)
				if i%2 == 0 {
					data[i] = filterFixtureData(i+1, 9)
				}
			}
			exec(metadataFilterUpsert, "example", "generation", ids, data)
		}},
		{"second generation and organization", func() {
			exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 SELECT 'example',version_id,'other',data FROM projection_metadata WHERE version_id<='v010'`)
			exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data) VALUES('elsewhere','v001','generation',$1::jsonb)`, filterFixtureData(1, 0))
		}},
		{"single and batch data updates", func() {
			exec(`UPDATE projection_metadata SET data=$1::jsonb WHERE version_id='v002' AND generation_id='generation'`, filterFixtureData(1, 3))
			exec(`UPDATE projection_metadata SET data=data WHERE version_id<='v020' AND generation_id='generation'`)
			exec(`UPDATE projection_metadata SET data='{}'::jsonb WHERE version_id IN ('v003','v004') AND generation_id='generation'`)
		}},
		{"conflict that does nothing", func() {
			exec(`INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 VALUES('example','v001','generation','{"ignored":true}'),('example','v161','generation',$1::jsonb) ON CONFLICT DO NOTHING`, filterFixtureData(2, 0))
		}},
		{"stored-only and sourceless versions", func() {
			filterFixtureUpsert(ctx, t, pool, []string{"v201", "v202", "v300"}, 4)
		}},
		{"single and batch deletes", func() {
			exec(`DELETE FROM projection_metadata WHERE version_id='v005' AND generation_id='generation'`)
			exec(`DELETE FROM projection_metadata WHERE version_id BETWEEN 'v100' AND 'v140' AND generation_id='generation'`)
			exec(`DELETE FROM projection_metadata WHERE organization='elsewhere'`)
		}},
		{"index build pending", func() {
			exec(`ALTER INDEX projection_metadata_filter_dates_lookup RENAME TO projection_metadata_filter_dates_hold`)
			filterFixtureUpsert(ctx, t, pool, filterFixtureIDs(150, 165), 5)
			exec(`UPDATE projection_metadata SET data=$1::jsonb WHERE version_id='v006' AND generation_id='generation'`, filterFixtureData(0, 8))
			exec(`DELETE FROM projection_metadata WHERE version_id='v007' AND generation_id='generation'`)
		}},
		{"bootstrap after the build", func() {
			exec(`ALTER INDEX projection_metadata_filter_dates_hold RENAME TO projection_metadata_filter_dates_lookup`)
			exec(`UPDATE projection_metadata SET data=data WHERE NOT filter_indexed`)
		}},
		{"pending marker set by an operator", func() {
			exec(`UPDATE projection_metadata SET filter_indexed=false WHERE version_id='v008' AND generation_id='generation'`)
			exec(`UPDATE projection_metadata SET data=data WHERE NOT filter_indexed`)
		}},
	}
	run := func() []string {
		exec(`TRUNCATE projection_metadata, projection_metadata_filter_values, facet_scopes, facet_fields, facet_values, facet_versions, facet_postings`)
		out := make([]string, len(steps))
		for i, step := range steps {
			step.run()
			out[i] = filterSnapshot(ctx, t, pool)
		}
		return out
	}

	exec(legacyMetadataFilterSync)
	legacy := run()
	before := filterSyncTriggerOIDs(ctx, t, pool)
	useStatementFilterSync(ctx, t, pool) // upgrade from the installed row triggers
	if filterSyncTriggerOIDs(ctx, t, pool) == before {
		t.Fatal("row triggers were not replaced")
	}
	installed := filterSyncTriggerOIDs(ctx, t, pool)
	useStatementFilterSync(ctx, t, pool)
	if filterSyncTriggerOIDs(ctx, t, pool) != installed {
		t.Fatal("an installed statement trigger set was reinstalled")
	}
	statement := run()

	for i, step := range steps {
		if legacy[i] != statement[i] {
			t.Fatalf("%s: statement triggers diverge from the row triggers\nrow triggers:\n%s\nstatement triggers:\n%s", step.name, legacy[i], statement[i])
		}
	}
	// The comparison alone passes if both sides are empty or both are wrong.
	final := statement[len(statement)-1]
	for _, want := range []string{
		"example|corpus|generation|v001|date|\"2026-10-01T05:30:00+05:30\"|1790812800000",
		"example|corpus|generation|v009|date|\"2026-13-45T00:00:00Z\"|NULL",
		"example|corpus|generation|v201|tags|\"a\"|NULL", // stored Version only
		"example|v300|generation|t|",                     // no source: indexed without entries
	} {
		if !strings.Contains(final, want) {
			t.Errorf("missing %q after the last step", want)
		}
	}
	if strings.Contains(final, "|f|") || strings.Contains(final, "|generation|v300|") {
		t.Error("pending markers or sourceless entries left behind")
	}
}

// Owns serialization of repeated publication: a writer waiting on the source
// row must replace, not merge with, the first writer's entries.
func TestMetadataFilterSyncSerializesRepeatedPublication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := filterFixturePool(ctx, t)
	first, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(ctx)
	ids := []string{"v001", "v002"}
	if _, err := first.Exec(ctx, metadataFilterUpsert, "example", "generation", ids, []string{`{"kind":"first"}`, `{"kind":"first"}`}); err != nil {
		t.Fatal(err)
	}
	observer, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Release()
	second, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Release()
	var secondPID, firstPID int32
	if err := second.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&secondPID); err != nil {
		t.Fatal(err)
	}
	if err := first.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&firstPID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := second.Exec(ctx, metadataFilterUpsert, "example", "generation", ids, []string{`{"kind":"second"}`, `{"kind":"second"}`})
		done <- err
	}()
	if err := waitForPostgresBlock(ctx, observer, secondPID, firstPID); err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got []string
	rows, err := pool.Query(ctx, `SELECT version_id||'='||value::text FROM projection_metadata_filter_values ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if want := `v001="second",v002="second"`; strings.Join(got, ",") != want {
		t.Fatalf("entries after repeated publication = %v, want %s", got, want)
	}
}

// Measures one batch of 160 Versions through the production upsert under the
// row triggers and the statement triggers; entries are replaced each time.
func BenchmarkProjectionMetadataBatchUpsert(b *testing.B) {
	ctx := context.Background()
	for _, mode := range []string{"row_triggers", "statement_triggers"} {
		b.Run(mode, func(b *testing.B) {
			pool := filterFixturePool(ctx, b)
			if mode == "row_triggers" {
				if _, err := pool.Exec(ctx, legacyMetadataFilterSync); err != nil {
					b.Fatal(err)
				}
			}
			ids := filterFixtureIDs(1, 160)
			filterFixtureUpsert(ctx, b, pool, ids, 0)
			var walStart, walEnd int64
			wal := `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(),'0/0')::bigint`
			if err := pool.QueryRow(ctx, wal).Scan(&walStart); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				filterFixtureUpsert(ctx, b, pool, ids, i+1)
			}
			b.StopTimer()
			if err := pool.QueryRow(ctx, wal).Scan(&walEnd); err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(walEnd-walStart)/float64(b.N), "wal-bytes/op")
		})
	}
}
