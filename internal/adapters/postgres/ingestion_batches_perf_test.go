package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ingestionBatchesPerfClaimer is one claim implementation under comparison.
type ingestionBatchesPerfClaimer func(ctx context.Context, pool *pgxpool.Pool, limit int) ([]content.DispatchBatch, error)

func ingestionBatchesPerfCurrent(ctx context.Context, pool *pgxpool.Pool, limit int) ([]content.DispatchBatch, error) {
	return postgres.MaterializationStore{Pool: pool}.ClaimIngestionBatches(ctx, limit)
}

// ingestionBatchesPerfLegacy is the former five-statement transaction: BEGIN,
// arrival probe, expired-batch reclaim, outbox move, INSERT and COMMIT. It is
// the parity reference and the paired benchmark baseline.
func ingestionBatchesPerfLegacy(ctx context.Context, pool *pgxpool.Pool, limit int) ([]content.DispatchBatch, error) {
	if _, selected := workqueue.Selected(ctx); !selected {
		live, err := ingestionBatchesPerfLegacy(workqueue.WithClass(ctx, workqueue.Live), pool, limit)
		if err != nil || len(live) >= limit {
			return live, err
		}
		bulk, err := ingestionBatchesPerfLegacy(workqueue.WithClass(ctx, workqueue.Bulk), pool, limit-len(live))
		return append(live, bulk...), err
	}
	var out []content.DispatchBatch
	for range limit {
		b, err := ingestionBatchesPerfLegacyClaim(ctx, pool)
		if err != nil {
			return out, err
		}
		if b.ID == "" {
			break
		}
		out = append(out, b)
		if len(b.Receipts) < 32 {
			break
		}
	}
	return out, nil
}

func ingestionBatchesPerfLegacyClaim(ctx context.Context, pool *pgxpool.Pool) (content.DispatchBatch, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return content.DispatchBatch{}, err
	}
	defer tx.Rollback(ctx)
	var b content.DispatchBatch
	q, _ := workqueue.Selected(ctx)
	outbox, batches := "ingestion_outbox", "ingestion_batches"
	if q == workqueue.Bulk {
		outbox, batches = "bulk_ingestion_outbox", "bulk_ingestion_batches"
	}
	var raw []byte
	var incoming time.Time
	err = tx.QueryRow(ctx, `SELECT enqueued_at FROM `+outbox+`
WHERE work_queue=$1 AND NOT dispatched
ORDER BY enqueued_at,organization,receipt_id FOR UPDATE SKIP LOCKED LIMIT 1`, q).Scan(&incoming)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return b, err
	}
	var before any
	if !incoming.IsZero() {
		before = incoming
	}
	err = tx.QueryRow(ctx, `WITH pending AS (
 SELECT id FROM `+batches+` WHERE lease_until<now() AND work_queue=$2
 AND enqueued_at <= COALESCE($1::timestamptz,'infinity'::timestamptz)
 ORDER BY enqueued_at,id FOR UPDATE SKIP LOCKED LIMIT 1
) UPDATE `+batches+` b SET lease_until=now()+interval '5 seconds'
FROM pending p WHERE b.id=p.id RETURNING b.id,b.receipts,b.work_queue`, before, q).Scan(&b.ID, &raw, &b.WorkQueue)
	if err == nil {
		if err = json.Unmarshal(raw, &b.Receipts); err != nil {
			return b, err
		}
		return b, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return b, err
	}
	rows, err := tx.Query(ctx, `WITH pending AS MATERIALIZED (
 SELECT organization,receipt_id FROM `+outbox+`
 WHERE work_queue=$1 AND NOT dispatched
 ORDER BY enqueued_at,organization,receipt_id FOR UPDATE SKIP LOCKED LIMIT 32
), moved AS (
 DELETE FROM `+outbox+` o USING pending p
 WHERE (o.organization,o.receipt_id)=(p.organization,p.receipt_id)
 RETURNING o.organization,o.receipt_id,o.enqueued_at,o.trace_context
) SELECT organization,receipt_id,enqueued_at,trace_context FROM moved ORDER BY enqueued_at,organization,receipt_id`, q)
	if err != nil {
		return b, err
	}
	var oldest time.Time
	var identity []string
	for rows.Next() {
		var d content.Dispatch
		var arrived time.Time
		if err = rows.Scan(&d.Organization, &d.ReceiptID, &arrived, &d.TraceContext); err != nil {
			rows.Close()
			return b, err
		}
		if oldest.IsZero() {
			oldest = arrived
		}
		b.Receipts = append(b.Receipts, d)
		identity = append(identity, d.Organization, d.ReceiptID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return b, err
	}
	if len(b.Receipts) == 0 {
		return b, tx.Commit(ctx)
	}
	b.ID, b.WorkQueue = content.StableID("ingestion-batch-v1", identity...), q
	raw, err = json.Marshal(b.Receipts)
	if err != nil {
		return b, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO `+batches+`(id,receipts,enqueued_at,lease_until,work_queue) VALUES($1,$2,$3,now()+interval '5 seconds',$4)`, b.ID, raw, oldest, b.WorkQueue); err != nil {
		return b, err
	}
	return b, tx.Commit(ctx)
}

// ingestionBatchesPerfAccept accepts n live receipts in arrival order across
// two organizations and returns their receipt IDs in that order.
func ingestionBatchesPerfAccept(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, n int) []string {
	tb.Helper()
	store := contentStores(pool)
	service := content.Service{Submissions: store, Receipts: store, RecordStore: store, Versions: store, Materialization: store}
	scopes := map[string]corpus.Scope{}
	corpora := map[string]string{}
	ids := make([]string, 0, n)
	for i := range n {
		org := fmt.Sprintf("ingestion-batches-perf-%d", i%2)
		scope, ok := scopes[org]
		if !ok {
			scope = corpus.Scope{Organization: org, Actions: []string{"corpora:write", "content:write"}, Corpora: []string{"*"}}
			c, _, err := (corpus.Service{Store: postgres.Store{Pool: pool}}).Create(ctx, scope, corpus.CreateInput{Key: "queue", Name: "Queue"})
			if err != nil {
				tb.Fatal(err)
			}
			scopes[org], corpora[org] = scope, c.ID
		}
		key := fmt.Sprint(i)
		receipt, err := service.Accept(ctx, scope, content.Command{Key: key, Source: content.Source{CorpusID: corpora[org], Namespace: "tests", RecordKey: key}, Content: content.Text{Kind: "text", Text: "Queued receipt"}})
		if err != nil {
			tb.Fatal(err)
		}
		ids = append(ids, receipt.ID)
	}
	return ids
}

// ingestionBatchesPerfDescribe renders claimed batches with receipts as
// arrival indexes and batch IDs as first-seen labels, so two databases with
// different receipt identities produce comparable transcripts.
func ingestionBatchesPerfDescribe(tb testing.TB, order map[string]int, labels map[string]string, got []content.DispatchBatch) string {
	tb.Helper()
	var parts []string
	for _, b := range got {
		identity := make([]string, 0, 2*len(b.Receipts))
		indexes := make([]string, 0, len(b.Receipts))
		for _, d := range b.Receipts {
			identity = append(identity, d.Organization, d.ReceiptID)
			i, ok := order[d.ReceiptID]
			if !ok {
				tb.Fatalf("batch %s returned unknown receipt %s", b.ID, d.ReceiptID)
			}
			indexes = append(indexes, fmt.Sprint(i))
		}
		if want := content.StableID("ingestion-batch-v1", identity...); b.ID != want {
			tb.Fatalf("batch ID %s does not identify its receipts (want %s)", b.ID, want)
		}
		label, seen := labels[b.ID]
		if !seen {
			label = fmt.Sprintf("B%d", len(labels))
			labels[b.ID] = label
		}
		parts = append(parts, fmt.Sprintf("%s[%s]@%s", label, strings.Join(indexes, ","), b.WorkQueue))
	}
	return strings.Join(parts, " ")
}

// ingestionBatchesPerfScenario drives one claim implementation through fresh
// claims, a skipped row lock, partial and full lease expiry, acknowledgement,
// and idle polls, returning a normalized transcript of every step.
func ingestionBatchesPerfScenario(t *testing.T, ctx context.Context, pool *pgxpool.Pool, claim ingestionBatchesPerfClaimer) []string {
	t.Helper()
	ids := ingestionBatchesPerfAccept(t, ctx, pool, 70)
	order := map[string]int{}
	for i, id := range ids {
		order[id] = i
	}
	labels := map[string]string{}
	var transcript []string
	var claimed []content.DispatchBatch
	step := func(name string, c context.Context, limit int) {
		t.Helper()
		got, err := claim(c, pool, limit)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		claimed = append(claimed, got...)
		transcript = append(transcript, name+": "+ingestionBatchesPerfDescribe(t, order, labels, got))
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	live := workqueue.WithClass(ctx, workqueue.Live)

	step("first", ctx, 1)
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lock.Exec(ctx, "SELECT 1 FROM ingestion_outbox WHERE receipt_id=$1 FOR UPDATE", ids[32]); err != nil {
		t.Fatal(err)
	}
	step("skip-locked-oldest", live, 1)
	if err = lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// B0 precedes the oldest arrival and is retried first; B1 is newer than
	// it and waits while the arrivals move into a short final group.
	exec("UPDATE ingestion_batches SET lease_until='-infinity'")
	step("expired-not-newer-than-arrival", ctx, 8)
	step("expired-after-outbox-drained", live, 8)
	step("all-leased-idle", ctx, 8)
	exec("UPDATE ingestion_batches SET lease_until='-infinity'")
	step("bounded-reclaim", ctx, 2)
	for _, b := range claimed {
		if err = (postgres.MaterializationStore{Pool: pool}).IngestionBatchDispatched(ctx, b.ID); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE ingestion_batches SET lease_until='-infinity'")
	step("acknowledged-idle", ctx, 8)
	step("bulk-idle", workqueue.WithClass(ctx, workqueue.Bulk), 8)

	var outbox, batches, receipts int
	if err = pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM ingestion_outbox),(SELECT count(*) FROM ingestion_batches),(SELECT count(*) FROM ingestion_receipts)").Scan(&outbox, &batches, &receipts); err != nil {
		t.Fatal(err)
	}
	return append(transcript, fmt.Sprintf("outbox=%d batches=%d receipts=%d", outbox, batches, receipts))
}

// The combined claim must produce exactly the former statement sequence's
// observable behavior: grouping, arrival order, SKIP LOCKED, reclaim
// eligibility relative to the oldest arrival, lease expiry and idle polls.
func TestIngestionBatchClaimMatchesLegacyStatements(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	legacy := ingestionBatchesPerfScenario(t, ctx, postgres.MigratedAdapterPool(t, ctx), ingestionBatchesPerfLegacy)
	current := ingestionBatchesPerfScenario(t, ctx, postgres.MigratedAdapterPool(t, ctx), ingestionBatchesPerfCurrent)
	if !reflect.DeepEqual(current, legacy) {
		t.Fatalf("combined claim diverged from legacy statements:\ncurrent: %q\nlegacy:  %q", current, legacy)
	}
	// Pin the reference itself so a shared regression cannot pass as parity.
	want := []string{
		"first: B0[" + ingestionBatchesPerfRange(0, 32) + "]@live",
		"skip-locked-oldest: B1[" + ingestionBatchesPerfRange(33, 65) + "]@live",
		"expired-not-newer-than-arrival: B0[" + ingestionBatchesPerfRange(0, 32) + "]@live B2[32,65,66,67,68,69]@live",
		"expired-after-outbox-drained: B1[" + ingestionBatchesPerfRange(33, 65) + "]@live",
		"all-leased-idle: ",
		"bounded-reclaim: B0[" + ingestionBatchesPerfRange(0, 32) + "]@live B2[32,65,66,67,68,69]@live",
		"acknowledged-idle: ",
		"bulk-idle: ",
		"outbox=0 batches=0 receipts=70",
	}
	if !reflect.DeepEqual(legacy, want) {
		t.Fatalf("legacy transcript:\n got %q\nwant %q", legacy, want)
	}
}

func ingestionBatchesPerfRange(from, to int) string {
	parts := make([]string, 0, to-from)
	for i := from; i < to; i++ {
		parts = append(parts, fmt.Sprint(i))
	}
	return strings.Join(parts, ",")
}

// ingestionBatchesPerfTracer counts client/server exchanges: each Exec or
// Query outside a batch and each SendBatch is one round trip. An optional
// fixed delay per exchange models network latency for paired benchmarks.
type ingestionBatchesPerfTracer struct {
	exchanges atomic.Int64
	delay     time.Duration
}

func (t *ingestionBatchesPerfTracer) exchange() {
	t.exchanges.Add(1)
	if t.delay > 0 {
		time.Sleep(t.delay)
	}
}

func (t *ingestionBatchesPerfTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	t.exchange()
	return ctx
}

func (*ingestionBatchesPerfTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *ingestionBatchesPerfTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	t.exchange()
	return ctx
}

func (*ingestionBatchesPerfTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
}

func (*ingestionBatchesPerfTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// ingestionBatchesPerfTracedPool opens a one-connection pool on the same
// database, so statement caches warm deterministically.
func ingestionBatchesPerfTracedPool(tb testing.TB, ctx context.Context, pool *pgxpool.Pool, tracer *ingestionBatchesPerfTracer) *pgxpool.Pool {
	tb.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tracer
	cfg.MinConns, cfg.MaxConns = 0, 1
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(traced.Close)
	return traced
}

// ingestionBatchesPerfPaths prepares the idle, reclaim and move claim paths
// on one live queue and restores each before a measured claim.
type ingestionBatchesPerfPaths struct {
	pool *pgxpool.Pool
}

func ingestionBatchesPerfNewPaths(tb testing.TB, ctx context.Context, pool *pgxpool.Pool) ingestionBatchesPerfPaths {
	tb.Helper()
	ingestionBatchesPerfAccept(tb, ctx, pool, 32)
	if _, err := pool.Exec(ctx, `CREATE TABLE ingestion_batches_perf_outbox AS SELECT * FROM ingestion_outbox`); err != nil {
		tb.Fatal(err)
	}
	return ingestionBatchesPerfPaths{pool: pool}
}

func (p ingestionBatchesPerfPaths) prepare(tb testing.TB, ctx context.Context, path string) {
	tb.Helper()
	var sql string
	switch path {
	case "idle":
		sql = `DELETE FROM ingestion_outbox; DELETE FROM ingestion_batches`
	case "reclaim":
		// One expired group and no arrivals: the claim must re-lease it.
		sql = `DELETE FROM ingestion_outbox; UPDATE ingestion_batches SET lease_until='-infinity'`
	case "move":
		sql = `DELETE FROM ingestion_batches; DELETE FROM ingestion_outbox; INSERT INTO ingestion_outbox SELECT * FROM ingestion_batches_perf_outbox`
	default:
		tb.Fatalf("unknown path %s", path)
	}
	if _, err := p.pool.Exec(ctx, sql); err != nil {
		tb.Fatal(err)
	}
}

func (p ingestionBatchesPerfPaths) check(tb testing.TB, path string, got []content.DispatchBatch, err error) {
	tb.Helper()
	want := 1
	if path == "idle" {
		want = 0
	}
	if err != nil || len(got) != want || (want == 1 && len(got[0].Receipts) != 32) {
		tb.Fatalf("%s claim: %+v (%v)", path, got, err)
	}
}

var ingestionBatchesPerfPathNames = []string{"idle", "reclaim", "move"}

// Each claim path is two exchanges: BEGIN with the combined claim, then
// COMMIT (with the INSERT when arrivals moved). The live queue is selected,
// so an idle poll does not also visit the bulk queue.
func TestIngestionBatchClaimExchangeBudget(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	paths := ingestionBatchesPerfNewPaths(t, ctx, pool)
	live := workqueue.WithClass(ctx, workqueue.Live)
	for _, impl := range []struct {
		name  string
		claim ingestionBatchesPerfClaimer
		want  map[string]int64
	}{
		{"current", ingestionBatchesPerfCurrent, map[string]int64{"idle": 2, "reclaim": 2, "move": 2}},
		{"legacy", ingestionBatchesPerfLegacy, map[string]int64{"idle": 5, "reclaim": 4, "move": 6}},
	} {
		tracer := &ingestionBatchesPerfTracer{}
		traced := ingestionBatchesPerfTracedPool(t, ctx, pool, tracer)
		// Warm the connection's statement cache on every path, then measure.
		for _, measured := range []bool{false, true} {
			for _, path := range []string{"move", "reclaim", "idle"} {
				paths.prepare(t, ctx, path)
				before := tracer.exchanges.Load()
				got, err := impl.claim(live, traced, 1)
				paths.check(t, path, got, err)
				if n := tracer.exchanges.Load() - before; measured && n != impl.want[path] {
					t.Errorf("%s %s claim used %d exchanges, want %d", impl.name, path, n, impl.want[path])
				}
			}
		}
	}
}

// A failed claim must leave no transaction open on the pooled connection
// and must not move arrivals out of the outbox.
func TestIngestionBatchClaimFailureRollsBack(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	ids := ingestionBatchesPerfAccept(t, ctx, pool, 3)
	cfg := pool.Config()
	cfg.MinConns, cfg.MaxConns = 0, 1
	single, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer single.Close()
	store := postgres.MaterializationStore{Pool: single}
	// A conflicting group ID fails the INSERT after the move succeeded.
	var trace string
	if err = pool.QueryRow(ctx, "SELECT trace_context FROM ingestion_outbox LIMIT 1").Scan(&trace); err != nil {
		t.Fatal(err)
	}
	var identity []string
	var orgs []string
	if err = pool.QueryRow(ctx, "SELECT array_agg(organization ORDER BY enqueued_at,organization,receipt_id) FROM ingestion_outbox").Scan(&orgs); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		identity = append(identity, orgs[i], id)
	}
	conflict := content.StableID("ingestion-batch-v1", identity...)
	if _, err = pool.Exec(ctx, `INSERT INTO ingestion_batches(id,receipts,enqueued_at,lease_until,work_queue) VALUES($1,'[{}]',now(),'infinity','live')`, conflict); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ClaimIngestionBatches(ctx, 1); err == nil {
		t.Fatalf("conflicting group ID claimed %+v", got)
	}
	var outbox int
	if err = pool.QueryRow(ctx, "SELECT count(*) FROM ingestion_outbox").Scan(&outbox); err != nil || outbox != len(ids) {
		t.Fatalf("failed claim moved arrivals: %d left (%v)", outbox, err)
	}
	if _, err = pool.Exec(ctx, "DELETE FROM ingestion_batches WHERE id=$1", conflict); err != nil {
		t.Fatal(err)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err := store.ClaimIngestionBatches(canceled, 1); err == nil {
		t.Fatal("canceled claim succeeded")
	}
	got, err := store.ClaimIngestionBatches(ctx, 1)
	if err != nil || len(got) != 1 || len(got[0].Receipts) != len(ids) || got[0].ID != conflict {
		t.Fatalf("claim after failures: %+v (%v)", got, err)
	}
	for i, d := range got[0].Receipts {
		if d.ReceiptID != ids[i] || d.TraceContext != trace {
			t.Fatalf("receipt %d: %+v, want %s", i, d, ids[i])
		}
	}
}

// Concurrent dispatchers that sometimes lose acknowledgements must hand out
// every arrival in exactly one immutable group, and drain the queue.
func TestIngestionBatchClaimConcurrentDispatchersPartitionArrivals(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool := postgres.MigratedAdapterPool(t, ctx)
	ids := ingestionBatchesPerfAccept(t, ctx, pool, 160)
	cfg := pool.Config()
	cfg.MaxConns = 8
	shared, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	store := postgres.MaterializationStore{Pool: shared}
	var mu sync.Mutex
	groups := map[string][]content.Dispatch{}
	owner := map[string]string{}
	var failure error
	fail := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if failure == nil {
			failure = err
		}
	}
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for n := 0; ctx.Err() == nil; n++ {
				got, err := store.ClaimIngestionBatches(ctx, 2)
				if err != nil {
					fail(err)
					return
				}
				if len(got) == 0 {
					var left int
					if err = shared.QueryRow(ctx, "SELECT (SELECT count(*) FROM ingestion_outbox)+(SELECT count(*) FROM ingestion_batches)").Scan(&left); err != nil {
						fail(err)
						return
					}
					if left == 0 {
						return
					}
					// Simulate lost acknowledgements reaching lease expiry.
					// Lock unlocked active leases in primary-key order so
					// concurrent workers cannot invert row lock order across
					// MVCC tuple relocations and deadlock (SQLSTATE 40P01).
					if _, err = shared.Exec(ctx, `WITH expired AS MATERIALIZED (
 SELECT id FROM ingestion_batches WHERE lease_until>'-infinity' ORDER BY id FOR UPDATE SKIP LOCKED
) UPDATE ingestion_batches b SET lease_until='-infinity' FROM expired e WHERE b.id=e.id`); err != nil {
						fail(err)
						return
					}
					continue
				}
				for i, b := range got {
					mu.Lock()
					if prior, seen := groups[b.ID]; seen && !reflect.DeepEqual(prior, b.Receipts) {
						mu.Unlock()
						fail(fmt.Errorf("group %s changed receipts", b.ID))
						return
					}
					groups[b.ID] = b.Receipts
					for _, d := range b.Receipts {
						if prev, taken := owner[d.ReceiptID]; taken && prev != b.ID {
							mu.Unlock()
							fail(fmt.Errorf("receipt %s in groups %s and %s", d.ReceiptID, prev, b.ID))
							return
						}
						owner[d.ReceiptID] = b.ID
					}
					mu.Unlock()
					// Drop every third acknowledgement on each worker.
					if (n+i+w)%3 == 0 {
						continue
					}
					if err = store.IngestionBatchDispatched(ctx, b.ID); err != nil {
						fail(err)
						return
					}
				}
			}
			fail(ctx.Err())
		})
	}
	wg.Wait()
	if failure != nil {
		t.Fatal(failure)
	}
	if len(owner) != len(ids) {
		t.Fatalf("dispatched %d of %d receipts", len(owner), len(ids))
	}
	for _, id := range ids {
		if _, ok := owner[id]; !ok {
			t.Fatalf("receipt %s never dispatched", id)
		}
	}
}

// BenchmarkIngestionBatchClaim pairs the legacy statement sequence with the
// combined claim on each path, with a fixed 1 ms delay per exchange to model
// network latency. Restoring each path's state is outside the timer.
func BenchmarkIngestionBatchClaim(b *testing.B) {
	ctx := b.Context()
	for _, delay := range []time.Duration{0, time.Millisecond} {
		for _, path := range ingestionBatchesPerfPathNames {
			for _, impl := range []struct {
				name  string
				claim ingestionBatchesPerfClaimer
			}{{"legacy", ingestionBatchesPerfLegacy}, {"combined", ingestionBatchesPerfCurrent}} {
				b.Run(fmt.Sprintf("rtt=%s/%s/%s", delay, path, impl.name), func(b *testing.B) {
					pool := postgres.MigratedAdapterPool(b, ctx)
					paths := ingestionBatchesPerfNewPaths(b, ctx, pool)
					tracer := &ingestionBatchesPerfTracer{}
					traced := ingestionBatchesPerfTracedPool(b, ctx, pool, tracer)
					live := workqueue.WithClass(ctx, workqueue.Live)
					paths.prepare(b, ctx, "move")
					got, err := impl.claim(live, traced, 1)
					paths.check(b, "move", got, err)
					tracer.delay = delay
					var exchanges int64
					b.ResetTimer()
					for range b.N {
						b.StopTimer()
						paths.prepare(b, ctx, path)
						before := tracer.exchanges.Load()
						b.StartTimer()
						got, err := impl.claim(live, traced, 1)
						b.StopTimer()
						exchanges += tracer.exchanges.Load() - before
						paths.check(b, path, got, err)
						b.StartTimer()
					}
					b.ReportMetric(float64(exchanges)/float64(b.N), "exchanges/op")
				})
			}
		}
	}
}
