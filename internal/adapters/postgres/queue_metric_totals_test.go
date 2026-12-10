package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type queueMetricRoundTripTrace struct {
	roundTrips int
	statements int
}

func (t *queueMetricRoundTripTrace) reset() {
	t.roundTrips, t.statements = 0, 0
}

func (t *queueMetricRoundTripTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	t.roundTrips++
	t.statements++
	return ctx
}
func (*queueMetricRoundTripTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *queueMetricRoundTripTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	t.roundTrips++
	if d.Batch != nil {
		t.statements += d.Batch.Len()
	}
	return ctx
}
func (*queueMetricRoundTripTrace) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
}
func (*queueMetricRoundTripTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func queueMetricTracedPool(t testing.TB, ctx context.Context, trace *queueMetricRoundTripTrace) *pgxpool.Pool {
	t.Helper()
	cfg := MigratedAdapterPool(t, ctx).Config()
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Two pending keys per source exercise retained cursors, erroring totals and
// completion together.
func seedQueueMetricBootstrapSources(t testing.TB, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	seedQueueCorpus(t, ctx, pool, "example")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO records(organization,id,corpus_id,namespace,record_key) VALUES
 ('example','record-ingestion-1','corpus','fixture','record-ingestion-1'),
 ('example','record-ingestion-2','corpus','fixture','record-ingestion-2'),
 ('example','record-delivery-1','corpus','fixture','record-delivery-1')`)
	exec(`INSERT INTO record_versions(
 organization,id,record_id,slot,digest,acceptance_order,source_position,
 text_blob_id,manifest_blob_id,provenance,baseline_ready,quarantined,processing,enrichment_state)
 VALUES('example','version-delivery-1','record-delivery-1','text','digest',1,'1','blob','blob','{}',true,false,'idle','idle')`)
	exec(`INSERT INTO ingestion_receipts(
 organization,id,request_key,canonical_request,command,corpus_id,record_id,acceptance_order,slot,digest,accepted_at)
 VALUES('example','receipt-1','receipt-1','','{}','corpus','record-ingestion-1',1,'text','digest-1',statement_timestamp()-interval '10 seconds'),
 ('example','receipt-2','receipt-2','','{}','corpus','record-ingestion-2',1,'text','digest-2',statement_timestamp()-interval '5 seconds')`)
	exec(`INSERT INTO saved_queries(organization,id,name,current_version_id)
 VALUES('example','query','Query','query-v1');
 INSERT INTO saved_query_versions(organization,saved_query_id,id,definition,corpus_ids)
 VALUES('example','query','query-v1','{}','{corpus}');
 INSERT INTO subscriptions(organization,id,name,current_version_id)
 VALUES('example','subscription','Subscription','subscription-v1');
 INSERT INTO subscription_versions(
 organization,subscription_id,id,saved_query_id,saved_query_version_id,evaluator,destination_id,activation_position)
 VALUES('example','subscription','subscription-v1','query','query-v1','{}','dest',0)`)
	exec(`INSERT INTO evaluation_intents(
 organization,subscription_version_id,sequence,subscription_id,corpus_id,record_id,record_version_id,state,error_code,available_at)
 VALUES('example','subscription-v1',1,'subscription','corpus','record-evaluation-1','version-evaluation-1','pending','',statement_timestamp()-interval '10 seconds'),
 ('example','subscription-v1',2,'subscription','corpus','record-evaluation-2','version-evaluation-2','pending','boom',statement_timestamp()-interval '5 seconds')`)
	exec(`INSERT INTO matches(
 organization,id,subscription_id,subscription_version_id,saved_query_id,saved_query_version_id,
 corpus_id,record_id,record_version_id,evidence,position)
 VALUES('example','match-1','subscription','subscription-v1','query','query-v1',
 'corpus','record-delivery-1','version-delivery-1','{}',1);
 INSERT INTO deliveries(organization,id,match_id,destination_id,event_kind,event_id,state)
 VALUES('example','delivery-1','match-1','dest','match.created','event-1','pending'),
 ('example','delivery-2','match-1','dest','match.updated','event-2','delivering');
 INSERT INTO delivery_outbox(organization,delivery_id,available_at)
 VALUES('example','delivery-1',statement_timestamp()),('example','delivery-2',statement_timestamp())`)
}

func queueMetricDueStates(t *testing.T, ctx context.Context, tx pgx.Tx) []queueMetricBootstrapState {
	t.Helper()
	rows, err := tx.Query(ctx, `SELECT b.source,b.organization,b.work_id,b.sequence,
 NOT policy.dirty_repair OR NOT b.initialized OR b.next_run='-infinity',policy.dirty_repair
 FROM queue_metric_bootstrap b CROSS JOIN (
  SELECT COALESCE((SELECT dirty_repair FROM queue_backlog_bootstrap WHERE singleton),false) AS dirty_repair
 ) policy
 WHERE b.source=ANY($1::text[]) AND (NOT b.initialized OR b.next_run<=statement_timestamp())
 ORDER BY b.source FOR UPDATE OF b`, queueMetricSources)
	if err != nil {
		t.Fatal(err)
	}
	states, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueMetricBootstrapState, error) {
		var state queueMetricBootstrapState
		err := row.Scan(&state.source, &state.org, &state.id, &state.sequence, &state.fast, &state.dirtyRepair)
		return state, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return states
}

func TestQueueMetricBootstrapBatchesPageReadsAndCursorUpdates(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	trace := &queueMetricRoundTripTrace{}
	pool := queueMetricTracedPool(t, ctx, trace)
	seedQueueMetricBootstrapSources(t, ctx, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err = ensureQueueMetricState(ctx, tx); err != nil {
		t.Fatal(err)
	}
	states := queueMetricDueStates(t, ctx, tx)
	if len(states) != len(queueMetricSources) {
		t.Fatalf("due metric sources=%d, want %d", len(states), len(queueMetricSources))
	}
	trace.reset()
	if err = collectQueueMetricBootstrapPages(ctx, tx, states, 1); err != nil {
		t.Fatal(err)
	}
	if more, err := advanceQueueMetricBootstrapCursors(ctx, tx, states, 1); err != nil || !more {
		t.Fatalf("first page continuation=%v error=%v, want true", more, err)
	}
	roundTrips, statements := trace.roundTrips, trace.statements
	if roundTrips != 2 {
		t.Fatalf("page reads and cursor updates used %d round trips, want 2 (one read batch and one UNNEST update) instead of %d sequential", roundTrips, 2*len(states))
	}
	if want := len(states) + 1; statements != want {
		t.Fatalf("page reads and cursor updates sent %d statements, want %d", statements, want)
	}
}

func TestQueueMetricBootstrapTotalAndCursorParity(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	seedQueueMetricBootstrapSources(t, ctx, pool)

	page := func() bool {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		more, err := advanceQueueMetricBootstrap(ctx, tx, 1)
		if err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return more
	}
	totals := func(want map[string][2]int64) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT source,coalesce(sum(pending),0)::bigint,coalesce(sum(erroring),0)::bigint
 FROM queue_metric_totals GROUP BY source`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		got := map[string][2]int64{}
		for rows.Next() {
			var source string
			var counts [2]int64
			if err := rows.Scan(&source, &counts[0], &counts[1]); err != nil {
				t.Fatal(err)
			}
			got[source] = counts
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for source, counts := range want {
			if got[source] != counts {
				t.Fatalf("%s totals=%v, want pending/erroring=%v (all=%v)", source, got[source], counts, got)
			}
		}
	}
	cursor := func(source, org, workID string, sequence int64, initialized, immediate bool) {
		t.Helper()
		var gotOrg, gotWorkID string
		var gotSequence int64
		var gotInitialized, gotImmediate bool
		if err := pool.QueryRow(ctx, `SELECT organization,work_id,sequence,initialized,next_run='-infinity'
 FROM queue_metric_bootstrap WHERE source=$1`, source).Scan(&gotOrg, &gotWorkID, &gotSequence, &gotInitialized, &gotImmediate); err != nil {
			t.Fatal(err)
		}
		if gotOrg != org || gotWorkID != workID || gotSequence != sequence || gotInitialized != initialized || gotImmediate != immediate {
			t.Fatalf("%s cursor=(%q,%q,%d,initialized=%v,immediate=%v), want (%q,%q,%d,initialized=%v,immediate=%v)",
				source, gotOrg, gotWorkID, gotSequence, gotInitialized, gotImmediate, org, workID, sequence, initialized, immediate)
		}
	}

	if !page() {
		t.Fatal("initial page did not request continuation")
	}
	totals(map[string][2]int64{"delivery": {1, 0}, "evaluation": {1, 0}, "ingestion": {1, 0}})
	cursor("delivery", "example", "delivery-1", 0, false, true)
	cursor("evaluation", "example", "subscription-v1", 1, false, true)
	cursor("ingestion", "example", "receipt-1", 0, false, true)

	if !page() {
		t.Fatal("second page did not request continuation")
	}
	totals(map[string][2]int64{"delivery": {2, 0}, "evaluation": {2, 1}, "ingestion": {2, 0}})
	cursor("delivery", "example", "delivery-2", 0, false, true)
	cursor("evaluation", "example", "subscription-v1", 2, false, true)
	cursor("ingestion", "example", "receipt-2", 0, false, true)

	if page() {
		t.Fatal("completed bootstrap requested continuation")
	}
	totals(map[string][2]int64{"delivery": {2, 0}, "evaluation": {2, 1}, "ingestion": {2, 0}})
	for _, source := range queueMetricSources {
		cursor(source, "", "", 0, true, false)
	}
}

func BenchmarkQueueMetricBootstrapPage(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool := queueWorkPool(b, ctx)
	if err := Migrate(ctx, pool); err != nil {
		b.Fatal(err)
	}
	seedQueueMetricBootstrapSources(b, ctx, pool)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if _, err := pool.Exec(ctx, `UPDATE queue_metric_bootstrap SET organization='',work_id='',sequence=0,initialized=false,next_run='-infinity';
 DELETE FROM queue_metric_items;
 UPDATE queue_metric_totals SET pending=0,erroring=0`); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		tx, err := pool.Begin(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if _, err = advanceQueueMetricBootstrap(ctx, tx, 1); err != nil {
			tx.Rollback(ctx)
			b.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
