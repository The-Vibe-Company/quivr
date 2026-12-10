package postgres

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Every top-level symbol of this file starts with quarantinePerf so that it
// cannot collide with helpers other files add to package postgres.

const quarantinePerfOrg = "quarantine-perf"

// quarantinePerfSeed inserts a Corpus, the blobs of n Parts and one quarantined
// Version per id, each on its own Record.
func quarantinePerfSeed(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, n int, versions ...string) {
	tb.Helper()
	exec := func(sql string, args ...any) {
		tb.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			tb.Fatal(err)
		}
	}
	exec(`INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
VALUES($1,'corpus','corpus',decode('','hex'),'Quarantine perf fixture','{}')`, quarantinePerfOrg)
	exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES($1,'blob','quarantine-perf','quarantine-perf',1)`, quarantinePerfOrg)
	for i := range n {
		sha := quarantinePerfSHA(i)
		exec(`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES($1,$2,$3,$3,1)`, quarantinePerfOrg, content.StableID("blob", quarantinePerfOrg, sha), sha)
	}
	for i, v := range versions {
		record := "record-" + v
		exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key) VALUES($1,$2,'corpus','docs',$2)`, quarantinePerfOrg, record)
		exec(`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,
 text_blob_id,manifest_blob_id,provenance,baseline_ready,quarantined,processing,error_code,quarantine_stage)
VALUES($1,$2,$3,'main',$2,$4,$5,'blob','blob','{}',false,true,'blocked','plugin_failed','normalization')`, quarantinePerfOrg, v, record, i+1, fmt.Sprint(i+1))
	}
}

func quarantinePerfSHA(i int) string { return fmt.Sprintf("quarantine-perf-%04d", i) }

// quarantinePerfParts returns n Parts; every third has no pack range, as a
// legacy standalone Part object.
func quarantinePerfParts(n int) []content.PartBlob {
	parts := make([]content.PartBlob, n)
	for i := range parts {
		parts[i] = content.PartBlob{Key: fmt.Sprintf("part-%04d", n-i), Role: "body", Blob: content.Blob{SHA256: quarantinePerfSHA(i)}}
		if i%3 != 2 {
			offset, length := int64(i*100), int64(100+i)
			parts[i].Pack = content.PackRange{Offset: &offset, Length: &length}
		}
	}
	return parts
}

// quarantinePerfLegacyParts is the replaced per-Part loop of republishAttempt,
// kept as the parity and benchmark reference.
func quarantinePerfLegacyParts(ctx context.Context, tx pgx.Tx, org, versionID string, parts []content.PartBlob) error {
	if _, err := tx.Exec(ctx, `DELETE FROM version_parts WHERE organization=$1 AND version_id=$2`, org, versionID); err != nil {
		return err
	}
	for _, part := range parts {
		if _, err := tx.Exec(ctx, `INSERT INTO version_parts(organization,version_id,part_key,role,blob_id,pack_offset,pack_length)
VALUES($1,$2,$3,$4,$5,$6,$7)`, org, versionID, part.Key, part.Role, content.StableID("blob", org, part.Blob.SHA256), part.Pack.Offset, part.Pack.Length); err != nil {
			return err
		}
	}
	return nil
}

// quarantinePerfBatchedParts is the pipelined replacement as republishAttempt
// sends it, without the Version update that follows in the same batch.
func quarantinePerfBatchedParts(ctx context.Context, tx pgx.Tx, org, versionID string, parts []content.PartBlob) error {
	writes := &pgx.Batch{}
	writes.Queue(`DELETE FROM version_parts WHERE organization=$1 AND version_id=$2`, org, versionID)
	queueRepublishedParts(writes, org, versionID, parts)
	_, err := sendQuarantineBatch(ctx, tx, writes)
	return err
}

type quarantinePerfPartRow struct {
	Key, Role, Blob string
	Offset, Length  *int64
}

func quarantinePerfPartRows(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, versionID string) []quarantinePerfPartRow {
	tb.Helper()
	rows, err := pool.Query(ctx, `SELECT part_key,role,blob_id,pack_offset,pack_length FROM version_parts WHERE organization=$1 AND version_id=$2 ORDER BY part_key`, quarantinePerfOrg, versionID)
	if err != nil {
		tb.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (quarantinePerfPartRow, error) {
		var r quarantinePerfPartRow
		return r, row.Scan(&r.Key, &r.Role, &r.Blob, &r.Offset, &r.Length)
	})
	if err != nil {
		tb.Fatal(err)
	}
	return out
}

func quarantinePerfInTx(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	tb.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Owns the republished Parts contract: the set-based insert stores exactly
// the rows of the per-Part loop, including NULL pack ranges, an empty Part
// list and the replacement of a previous normalization's Parts.
func TestQuarantinePerfRepublishedPartsMatchPerPartInserts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := MigratedAdapterPool(t, ctx)
	const most = 40
	quarantinePerfSeed(t, ctx, pool, most, "legacy", "batched")
	for _, n := range []int{3, 0, 1, most, 7} {
		parts := quarantinePerfParts(n)
		for version, write := range map[string]func(context.Context, pgx.Tx, string, string, []content.PartBlob) error{
			"legacy": quarantinePerfLegacyParts, "batched": quarantinePerfBatchedParts,
		} {
			if err := quarantinePerfInTx(t, ctx, pool, func(tx pgx.Tx) error { return write(ctx, tx, quarantinePerfOrg, version, parts) }); err != nil {
				t.Fatalf("%s with %d parts: %v", version, n, err)
			}
		}
		legacy, batched := quarantinePerfPartRows(t, ctx, pool, "legacy"), quarantinePerfPartRows(t, ctx, pool, "batched")
		if len(batched) != n || !reflect.DeepEqual(legacy, batched) {
			t.Fatalf("%d parts: batched rows %+v, per-part rows %+v", n, batched, legacy)
		}
		nulls := 0
		for _, r := range batched {
			if (r.Offset == nil) != (r.Length == nil) {
				t.Fatalf("pack range half NULL: %+v", r)
			}
			if r.Offset == nil {
				nulls++
			}
		}
		if nulls != n/3 {
			t.Fatalf("%d parts: %d NULL pack ranges, want %d", n, nulls, n/3)
		}
	}
}

// Owns error parity and cleanup: a repeated Part key and an unknown blob fail
// with the same SQLSTATE and constraint as the per-Part loop, the
// transaction keeps no partial Parts, and the only pooled connection stays
// usable once the batch failed.
func TestQuarantinePerfRepublishedPartsErrorParity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := MigratedAdapterPool(t, ctx)
	quarantinePerfSeed(t, ctx, base, 4, "legacy", "batched")
	cfg := base.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for _, version := range []string{"legacy", "batched"} {
		if err := quarantinePerfInTx(t, ctx, pool, func(tx pgx.Tx) error {
			return quarantinePerfLegacyParts(ctx, tx, quarantinePerfOrg, version, quarantinePerfParts(2))
		}); err != nil {
			t.Fatal(err)
		}
	}
	duplicate := quarantinePerfParts(3)
	duplicate[2].Key = duplicate[0].Key
	unknown := quarantinePerfParts(3)
	unknown[1].Blob.SHA256 = "missing"
	for name, parts := range map[string][]content.PartBlob{"duplicate": duplicate, "unknown-blob": unknown} {
		var legacy, batched *pgconn.PgError
		errLegacy := quarantinePerfInTx(t, ctx, pool, func(tx pgx.Tx) error {
			return quarantinePerfLegacyParts(ctx, tx, quarantinePerfOrg, "legacy", parts)
		})
		errBatched := quarantinePerfInTx(t, ctx, pool, func(tx pgx.Tx) error {
			return quarantinePerfBatchedParts(ctx, tx, quarantinePerfOrg, "batched", parts)
		})
		if !errors.As(errLegacy, &legacy) || !errors.As(errBatched, &batched) {
			t.Fatalf("%s: errors %v and %v", name, errLegacy, errBatched)
		}
		if legacy.Code != batched.Code || legacy.ConstraintName != batched.ConstraintName || legacy.TableName != batched.TableName {
			t.Fatalf("%s: batched %s %s, per-part %s %s", name, batched.Code, batched.ConstraintName, legacy.Code, legacy.ConstraintName)
		}
		// Both rolled back to the two Parts committed before.
		if rows := quarantinePerfPartRows(t, ctx, pool, "batched"); len(rows) != 2 || !reflect.DeepEqual(rows, quarantinePerfPartRows(t, ctx, pool, "legacy")) {
			t.Fatalf("%s: rows after the failure %+v", name, rows)
		}
	}
}

// quarantinePerfTracer records each client/server exchange: one statement, or
// one pipelined batch with its statements in queue order.
type quarantinePerfTracer struct {
	mu        sync.Mutex
	exchanges [][]string
}

func (tr *quarantinePerfTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.exchanges = append(tr.exchanges, []string{d.SQL})
	return ctx
}

func (*quarantinePerfTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *quarantinePerfTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	statements := make([]string, 0, d.Batch.Len())
	for _, q := range d.Batch.QueuedQueries {
		statements = append(statements, q.SQL)
	}
	tr.exchanges = append(tr.exchanges, statements)
	return ctx
}

func (*quarantinePerfTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*quarantinePerfTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

func (tr *quarantinePerfTracer) take() [][]string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := tr.exchanges
	tr.exchanges = nil
	return out
}

func quarantinePerfTracedPool(t *testing.T, base *pgxpool.Pool) (*pgxpool.Pool, *quarantinePerfTracer) {
	t.Helper()
	tracer := &quarantinePerfTracer{}
	cfg := base.Config()
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, tracer
}

// Owns the release round trips: its two writes and the Version's Record
// lookup travel in one batch, in that order, before the Record observation;
// the Version is released, and a missing Version is still not observed.
func TestQuarantinePerfReleasePipelinesWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := MigratedAdapterPool(t, ctx)
	quarantinePerfSeed(t, ctx, base, 0, "released")
	pool, tracer := quarantinePerfTracedPool(t, base)
	for _, version := range []string{"released", "missing"} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tracer.take()
		if err = release(ctx, tx, quarantinePerfOrg, version, "receipt-"+version); err != nil {
			t.Fatal(err)
		}
		exchanges := tracer.take()
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		first := exchanges[0]
		if len(first) != 3 || !strings.HasPrefix(first[0], "UPDATE ingestion_receipts") || !strings.HasPrefix(first[1], "UPDATE record_versions") || first[2] != quarantineVersionRecordSQL {
			t.Fatalf("%s: first exchange %q", version, first)
		}
		want := 2
		if version == "missing" {
			want = 1
		}
		if len(exchanges) != want {
			t.Fatalf("%s: %d exchanges, want %d: %q", version, len(exchanges), want, exchanges)
		}
		if version == "missing" {
			continue
		}
		if !reflect.DeepEqual(exchanges[1], recordObservationSQL) {
			t.Fatalf("observation exchange %q", exchanges[1])
		}
		var quarantined bool
		var processing, code string
		if err = pool.QueryRow(ctx, `SELECT quarantined,processing,error_code FROM record_versions WHERE organization=$1 AND id=$2`, quarantinePerfOrg, version).Scan(&quarantined, &processing, &code); err != nil {
			t.Fatal(err)
		}
		if quarantined || processing != "queued" || code != "" {
			t.Fatalf("released Version: quarantined=%t processing=%q code=%q", quarantined, processing, code)
		}
	}
}

// Owns the settle round trips: the item update and the Record lookup share
// one exchange, and the counters still precede the Record observation.
func TestQuarantinePerfSettlePipelinesItemUpdate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := MigratedAdapterPool(t, ctx)
	quarantinePerfSeed(t, ctx, base, 0, "settled")
	pool, tracer := quarantinePerfTracedPool(t, base)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	tracer.take()
	if err = settle(ctx, tx, quarantinePerfOrg, "operation", "settled", "skipped", "withdrawn"); err != nil {
		t.Fatal(err)
	}
	exchanges := tracer.take()
	if len(exchanges) != 3 || len(exchanges[0]) != 2 || !strings.HasPrefix(exchanges[0][0], "UPDATE quarantine_reprocess_items") || exchanges[0][1] != quarantineVersionRecordSQL ||
		!strings.HasPrefix(exchanges[1][0], "UPDATE operations SET counters") || !reflect.DeepEqual(exchanges[2], recordObservationSQL) {
		t.Fatalf("settle exchanges %q", exchanges)
	}
}

// quarantinePerfLegacyRelease is the replaced sequential release.
func quarantinePerfLegacyRelease(ctx context.Context, tx pgx.Tx, org, versionID, receiptID string) error {
	if _, err := tx.Exec(ctx, `UPDATE ingestion_receipts SET work_queue='bulk' WHERE organization=$1 AND id=$2`, org, receiptID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE record_versions SET quarantined=false,quarantine=NULL,quarantine_stage=NULL,quarantined_at=NULL,processing='queued',error_code='' WHERE organization=$1 AND id=$2`, org, versionID); err != nil {
		return err
	}
	return observeQueueVersion(ctx, tx, org, versionID)
}

// quarantinePerfBench runs fn in a transaction it rolls back, so every
// iteration starts from the same rows.
func quarantinePerfBench(b *testing.B, pool *pgxpool.Pool, fn func(context.Context, pgx.Tx) error) {
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		tx, err := pool.Begin(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if err = fn(ctx, tx); err != nil {
			b.Fatal(err)
		}
		if err = tx.Rollback(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkQuarantinePerfRepublishParts pairs the per-Part loop with the
// pipelined UNNEST replacement of a renormalized Version's Parts.
func BenchmarkQuarantinePerfRepublishParts(b *testing.B) {
	ctx := b.Context()
	pool := MigratedAdapterPool(b, ctx)
	const most = 64
	quarantinePerfSeed(b, ctx, pool, most, "bench")
	for _, n := range []int{1, 8, most} {
		parts := quarantinePerfParts(n)
		for _, impl := range []struct {
			name  string
			write func(context.Context, pgx.Tx, string, string, []content.PartBlob) error
		}{{"legacy", quarantinePerfLegacyParts}, {"unnest", quarantinePerfBatchedParts}} {
			b.Run(fmt.Sprintf("parts=%d/%s", n, impl.name), func(b *testing.B) {
				quarantinePerfBench(b, pool, func(ctx context.Context, tx pgx.Tx) error {
					return impl.write(ctx, tx, quarantinePerfOrg, "bench", parts)
				})
			})
		}
	}
}

// BenchmarkQuarantinePerfRelease pairs the sequential release with the
// pipelined one.
func BenchmarkQuarantinePerfRelease(b *testing.B) {
	ctx := b.Context()
	pool := MigratedAdapterPool(b, ctx)
	quarantinePerfSeed(b, ctx, pool, 0, "bench")
	for _, impl := range []struct {
		name    string
		release func(context.Context, pgx.Tx, string, string, string) error
	}{{"legacy", quarantinePerfLegacyRelease}, {"batched", release}} {
		b.Run(impl.name, func(b *testing.B) {
			quarantinePerfBench(b, pool, func(ctx context.Context, tx pgx.Tx) error {
				return impl.release(ctx, tx, quarantinePerfOrg, "bench", "receipt")
			})
		})
	}
}
