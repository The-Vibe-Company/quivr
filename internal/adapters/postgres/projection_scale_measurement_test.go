package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// QUIVR_MEASURE=1 QUIVR_ADAPTER_CONFIG=/path/to/config.json go test ./internal/adapters/postgres -run ^TestProjectionScaleMeasurement$ -count=1 -v
func TestProjectionScaleMeasurement(t *testing.T) {
	if os.Getenv("QUIVR_MEASURE") != "1" {
		t.Skip("opt-in PostgreSQL performance measurement")
	}
	t.Run("metadata", measureConcurrentProjectionMetadata)
	t.Run("purge", measureVersionPurge)
}

func projectionScalePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := t.Context()
	pool := queueWorkPool(t, ctx)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := pool.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&version); err != nil || version != 170012 {
		t.Fatalf("requires PostgreSQL 17.12, got %d: %v", version, err)
	}
	for _, sql := range []string{
		`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
			VALUES ('fixture','corpus','fixture','','Fixture','{}')`,
		`INSERT INTO projection_generations(id,collection,profile_version,active) VALUES ('generation','Fixture','fixture',true)`,
		`INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES ('fixture','corpus','generation')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	return pool
}

func measureConcurrentProjectionMetadata(t *testing.T) {
	ctx := t.Context()
	admin := projectionScalePool(t)
	config := admin.Config()
	config.MaxConns = 17
	config.MinConns = 17
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	const workers, iterations, batch = 16, 100, 16
	journal := JournalStore{Pool: pool}
	if err := journal.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		more, err := (QueueSnapshots{Pool: pool}).Maintain(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	if err := journal.SetParallel(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ALTER TABLE facet_scopes SET (autovacuum_enabled=false);
INSERT INTO facet_scopes(organization,corpus_id,generation_id) VALUES ('fixture','corpus','generation');
INSERT INTO records(organization,id,corpus_id,namespace,record_key,desired_version_id)
SELECT 'fixture','r'||i,'corpus','source',i::text,'v'||i FROM generate_series(0,25599) i;
INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
SELECT 'fixture',id,'slot',id,desired_version_id,1,'','{}' FROM records WHERE organization='fixture';
ANALYZE records; ANALYZE accepted_revisions;`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `VACUUM (ANALYZE) facet_scopes`); err != nil {
		t.Fatal(err)
	}
	connections := make([]*pgxpool.Conn, workers)
	for i := range connections {
		connections[i], err = pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, conn := range connections {
		conn.Release()
	}
	store := RecordStore{Pool: pool}
	durations := make([]time.Duration, workers*iterations)
	errs := make(chan error, workers)
	start := make(chan struct{})
	var ready, finished sync.WaitGroup
	ready.Add(workers)
	for worker := range workers {
		finished.Go(func() {
			batches := make([][]retrieval.VersionMetadata, iterations)
			for i := range iterations {
				batches[i] = make([]retrieval.VersionMetadata, batch)
				for j := range batch {
					id := (worker*iterations+i)*batch + j
					batches[i][j] = retrieval.VersionMetadata{VersionID: fmt.Sprintf("v%d", id), Values: map[string]any{
						"category": fmt.Sprintf("category-%d", j%4),
						"code":     fmt.Sprintf("code-%d", id),
					}}
				}
			}
			ready.Done()
			<-start
			for i, items := range batches {
				before := time.Now()
				if err := store.SaveProjectionMetadataBatch(ctx, "fixture", "generation", items); err != nil {
					errs <- err
					return
				}
				durations[worker*iterations+i] = time.Since(before)
			}
		})
	}
	ready.Wait()
	before := time.Now()
	close(start)
	finished.Wait()
	elapsed := time.Since(before)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	// Flush every backend's local counters before reading the cumulative view.
	for i := range connections {
		connections[i], err = pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := connections[i].Exec(ctx, "SELECT pg_stat_force_next_flush()"); err != nil {
			t.Fatal(err)
		}
	}
	for _, conn := range connections {
		conn.Release()
	}
	var dead, postings int
	if err := admin.QueryRow(ctx, `SELECT n_dead_tup, (SELECT count(*) FROM facet_postings)
FROM pg_stat_user_tables WHERE relname='facet_scopes'`).Scan(&dead, &postings); err != nil {
		t.Fatal(err)
	}
	if want := workers * iterations * batch * 2; postings != want {
		t.Fatalf("published %d facet postings, want %d", postings, want)
	}
	slices.Sort(durations)
	t.Logf("metadata workers=%d batch=%d operations=%d elapsed=%s ops/sec=%.3f p50=%s p95=%s facet_scopes_dead=%d",
		workers, batch, len(durations), elapsed, float64(len(durations))/elapsed.Seconds(),
		durations[len(durations)/2-1], durations[len(durations)*95/100-1], dead)
}

func measureVersionPurge(t *testing.T) {
	ctx := t.Context()
	admin := projectionScalePool(t)
	const rows, batch = 50001, 128
	if _, err := admin.Exec(ctx, `INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES ('fixture','blob','blob','blob',1);
CREATE TEMP TABLE measurement_versions AS
SELECT i, CASE WHEN i=50001 THEN 'zz-target' ELSE 'v-'||lpad(i::text,6,'0') END AS version_id
FROM generate_series(1,50001) i;
INSERT INTO records(organization,id,corpus_id,namespace,record_key,current_version_id)
SELECT 'fixture','r'||i,'corpus','source',i::text,CASE WHEN i<>50001 THEN version_id END FROM measurement_versions;
INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance)
SELECT 'fixture',version_id,'r'||i,'slot',version_id,1,'','blob','blob','{}' FROM measurement_versions;
INSERT INTO segmentations(organization,id,version_id,recipe,digest)
SELECT 'fixture','s'||i,version_id,'fixture',version_id FROM measurement_versions;
INSERT INTO projection_coverage(organization,version_id,generation_id,segmentation_id)
SELECT 'fixture',version_id,'generation','s'||i FROM measurement_versions;
INSERT INTO projection_metadata(organization,version_id,generation_id,data)
SELECT 'fixture',version_id,'generation','{"category":"common"}' FROM measurement_versions;
INSERT INTO storage_organizations(organization) VALUES ('fixture');
INSERT INTO embedding_files(organization_id,version_id,segmentation_id,space_id,corpus_id,recipe,producer,object_key,sha256,byte_length,dimensions,row_count,presence)
SELECT o.id,m.version_id,'s'||m.i,1,'corpus','fixture','fixture','fixture',decode(repeat('00',32),'hex'),4,1,1,decode('01','hex')
FROM storage_organizations o CROSS JOIN measurement_versions m ORDER BY m.i;
INSERT INTO compact_embedding_coverage(organization_id,file_id,generation_id,covered)
SELECT organization_id,id,'generation',decode('01','hex') FROM embedding_files;
INSERT INTO projection_purges(organization,kind,version_id) VALUES ('fixture','version','zz-target');
ANALYZE projection_metadata; ANALYZE projection_coverage; ANALYZE compact_embedding_coverage; ANALYZE embedding_files;`); err != nil {
		t.Fatal(err)
	}
	tracer := &projectionPurgeExplain{pool: admin}
	config := admin.Config()
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store := PurgeStore{Pool: pool}
	item := retrieval.PurgeItem{Kind: retrieval.PurgeVersion, Organization: "fixture", VersionID: "zz-target"}
	remaining := func() int {
		t.Helper()
		var count int
		if err := admin.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM projection_metadata WHERE organization='fixture' AND version_id='zz-target')+
 (SELECT count(*) FROM projection_coverage WHERE organization='fixture' AND version_id='zz-target')+
 (SELECT count(*) FROM compact_embedding_coverage WHERE file_id=50001)`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	var elapsed time.Duration
	before := remaining()
	if before != 3 {
		t.Fatalf("fixture contains %d target rows, want 3", before)
	}
	removed := map[int]int{}
	for call := 1; call <= 3*rows/batch+4; call++ {
		tracer.elapsed = 0
		start := time.Now()
		done, err := store.RecordPurge(ctx, item, 0, true, batch)
		elapsed += time.Since(start) - tracer.elapsed
		if err != nil || tracer.err != nil {
			t.Fatalf("purge call %d: purge=%v explain=%v", call, err, tracer.err)
		}
		after := remaining()
		if before != after {
			removed[call] = before - after
		}
		before = after
		if done {
			if after != 0 {
				t.Fatalf("purge completed with %d target rows remaining", after)
			}
			var survivors int
			if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM projection_metadata)
			+(SELECT count(*) FROM projection_coverage)+(SELECT count(*) FROM compact_embedding_coverage)`).Scan(&survivors); err != nil || survivors != 3*(rows-1) {
				t.Fatalf("unrelated rows left=%d, want %d: %v", survivors, 3*(rows-1), err)
			}
			t.Logf("purge initial_rows_per_table=%d batch=%d calls=%d elapsed=%s shared_hits=%v shared_reads=%v deleted_by_call=%v",
				rows, batch, call, elapsed, tracer.hits, tracer.reads, removed)
			return
		}
	}
	t.Fatal("purge did not finish")
}

// Replay each live candidate statement against the same committed fixtures
// immediately before it runs. Roll back EXPLAIN's writes and exclude its
// wall time. Each stage owns a distinct table, so earlier stages in the same
// transaction cannot affect the later statement's candidate set.
type projectionPurgeExplain struct {
	pool        *pgxpool.Pool
	hits, reads [3]int
	elapsed     time.Duration
	err         error
}

func (p *projectionPurgeExplain) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if p.err != nil || !strings.Contains(data.SQL, "WITH candidates AS MATERIALIZED") {
		return ctx
	}
	stage := 0
	if strings.Contains(data.SQL, "DELETE FROM projection_coverage") {
		stage = 1
	} else if strings.Contains(data.SQL, "DELETE FROM projection_metadata") {
		stage = 2
	}
	start := time.Now()
	defer func() { p.elapsed += time.Since(start) }()
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		p.err = err
		return ctx
	}
	defer tx.Rollback(ctx)
	args := slices.Clone(data.Args)
	for i, arg := range args {
		if value, ok := arg.(string); ok {
			args[i] = pgtype.Text{String: value, Valid: true}
		}
	}
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+data.SQL, args...).Scan(&raw); err != nil {
		p.err = err
		return ctx
	}
	var explain []struct {
		Plan struct {
			Hits  int `json:"Shared Hit Blocks"`
			Reads int `json:"Shared Read Blocks"`
		}
	}
	if err := json.Unmarshal(raw, &explain); err != nil {
		p.err = err
		return ctx
	}
	p.hits[stage] += explain[0].Plan.Hits
	p.reads[stage] += explain[0].Plan.Reads
	return ctx
}

func (*projectionPurgeExplain) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
