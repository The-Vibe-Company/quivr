package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type parallelQueueReconciliationResult struct {
	more bool
	err  error
}

// Authoring gate: this owns the PostgreSQL concurrency contract that parallel
// producers can commit while a reconciler waits on hashed aggregate rows, and
// that a correction can advance an already-dirty Record without waiting for
// that reconciler. Existing queue owners cover legacy recounts, maintenance
// repair, and stale snapshot reads independently; none holds the aggregate
// stripes in one pool while exercising real SubmissionStore.Accept in another.
// The regression is a reconciler that takes a Record observation lock before
// its aggregate lock, which would block the correction and transfer the old
// counter wait into the producer transaction.
func TestParallelQueueProducersStayAvailableUntilBoundedDrain(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool := adapterPool(t, ctx)
	org := fmt.Sprintf("adapter-parallel-queue-%d", time.Now().UnixNano())
	corpora := postgres.Store{Pool: pool}
	c, _, err := corpora.Create(ctx, org, corpus.CreateInput{Key: "parallel-queue", Name: "Parallel queue"})
	if err != nil {
		t.Fatal(err)
	}
	scope := corpus.Scope{Organization: org, Corpora: []string{c.ID}}
	submissions := postgres.SubmissionStore{Pool: pool}
	snapshots := postgres.QueueSnapshots{Pool: pool}

	// Finish bootstrap without forcing an unrelated full-installation repair.
	// Legacy producers maintain the new fixture's contributions synchronously.
	for {
		more, err := snapshots.Maintain(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}
	unrelated, err := submissions.Accept(ctx, scope, content.Command{
		Key:     "unrelated",
		Source:  content.Source{CorpusID: c.ID, Namespace: "parallel", RecordKey: "unrelated"},
		Content: content.Text{Kind: "text", Text: "unrelated"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed a bulk evaluation on the unrelated Record. Its completion must not
	// wait for aggregate stripes, and the drain must remove its contribution.
	const evalID = "parallel-queue-eval"
	for _, sql := range []string{
		`INSERT INTO content_blobs(organization,blob_id,object_key,sha256,byte_length) VALUES($1,'blob','key','digest',1)`,
		`INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,provenance,text_blob_id,manifest_blob_id,baseline_ready)
		 SELECT $1,'eval-version',r.id,'eval-slot','digest',1,'','{}','blob','blob',true FROM records r WHERE r.organization=$1`,
		`INSERT INTO pipeline_plans(id) SELECT $1`,
		`INSERT INTO plugin_registrations(id,plugin_id,version,endpoint,manifest_digest,contributions,roles,state)
		 SELECT $1,'plugin','1','http://example.test','digest','{}','{}','active'`,
	} {
		if _, err = pool.Exec(ctx, sql, org); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(ctx, `INSERT INTO ingestion_evaluations(organization,id,record_id,version_id,generation_id,plugin_id,registration_id,plan_id,spaces,work_queue)
	 SELECT $1,$2,$3,'eval-version',id,'plugin',$1,$1,'{}','bulk' FROM projection_generations WHERE active`, org, evalID, unrelated.RecordID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO parallel_queue_observations(organization,record_id,revision,changed_at,dirty_since)
	 VALUES($1,$2,1,clock_timestamp(),clock_timestamp())`, org, unrelated.RecordID); err != nil {
		t.Fatal(err)
	}
	if _, err = snapshots.ReconcileParallelQueue(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	assertEvaluationPending := func(want bool) {
		t.Helper()
		var pending bool
		err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM queue_backlog_documents
		 WHERE organization=$1 AND queue='bulk' AND document_id='eval-version')`, org).Scan(&pending)
		if err != nil || pending != want {
			t.Fatalf("evaluation contribution pending=%t, want %t (err %v)", pending, want, err)
		}
	}
	assertEvaluationPending(true)

	if _, err = pool.Exec(ctx, `UPDATE queue_backlog_snapshots SET observed_at='-infinity',published_at='-infinity'`); err != nil {
		t.Fatal(err)
	}
	if err = snapshots.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	baseline, err := snapshots.QueueBacklog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var baselineWaiting, baselineIngestion int64
	for _, status := range baseline {
		if status.Queue == "live" {
			baselineWaiting = status.Waiting
			baselineIngestion = *status.IngestionWaiting
		}
	}
	baselineMetric, _, err := (postgres.MaterializationStore{Pool: pool}).IngestionBacklog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	journal := postgres.JournalStore{Pool: pool}
	if err = journal.SetParallel(ctx, true); err != nil {
		t.Fatal(err)
	}
	parallel := true
	defer func() {
		if parallel {
			if err := journal.SetParallel(context.Background(), false); err != nil {
				t.Logf("restore legacy journal mode: %v", err)
			}
		}
	}()

	dirty, err := submissions.Accept(ctx, scope, content.Command{
		Key:     "dirty",
		Source:  content.Source{CorpusID: c.ID, Namespace: "parallel", RecordKey: "dirty"},
		Content: content.Text{Kind: "text", Text: "first"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var revision, applied int64
	if err = pool.QueryRow(ctx, `SELECT revision,applied_revision FROM parallel_queue_observations WHERE organization=$1 AND record_id=$2`, org, dirty.RecordID).Scan(&revision, &applied); err != nil {
		t.Fatal(err)
	}
	if revision <= applied {
		t.Fatalf("accepted Record was not dirty: revision=%d applied=%d", revision, applied)
	}

	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	blockerReleased := false
	defer func() {
		if !blockerReleased {
			_ = blocker.Rollback(context.Background())
		}
	}()
	var lockedRecord string
	if err = blocker.QueryRow(ctx, `SELECT record_id FROM queue_enrichment_records WHERE organization=$1 AND record_id=$2 FOR UPDATE`, org, unrelated.RecordID).Scan(&lockedRecord); err != nil {
		t.Fatal(err)
	}
	if lockedRecord != unrelated.RecordID {
		t.Fatalf("locked enrichment Record=%q, want %q", lockedRecord, unrelated.RecordID)
	}
	var backlogRows int
	rows, err := blocker.Query(ctx, `SELECT queue FROM queue_backlog_totals WHERE stripe=(hashtextextended($1,0)&63)::integer ORDER BY queue FOR UPDATE`, org)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		backlogRows++
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if backlogRows != 2 {
		t.Fatalf("locked backlog rows=%d, want live and bulk", backlogRows)
	}
	var metricRows int
	rows, err = blocker.Query(ctx, `SELECT source FROM queue_metric_totals WHERE stripe=(hashtextextended($1,0)&63)::integer ORDER BY source FOR UPDATE`, org)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		metricRows++
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if metricRows != 3 {
		t.Fatalf("locked metric rows=%d, want three source stripes", metricRows)
	}

	reconcilerConfig := pool.Config().Copy()
	reconcilerConfig.MaxConns = 1
	if reconcilerConfig.ConnConfig.RuntimeParams == nil {
		reconcilerConfig.ConnConfig.RuntimeParams = map[string]string{}
	}
	const reconcilerApplication = "parallel-queue-reconciler"
	reconcilerConfig.ConnConfig.RuntimeParams["application_name"] = reconcilerApplication
	reconcilerPool, err := pgxpool.NewWithConfig(ctx, reconcilerConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(context.Background()); reconcilerPool.Close() }()
	reconciled := make(chan parallelQueueReconciliationResult, 1)
	go func() {
		more, err := (postgres.QueueSnapshots{Pool: reconcilerPool}).ReconcileParallelQueue(ctx, 1)
		reconciled <- parallelQueueReconciliationResult{more: more, err: err}
	}()
	waitForParallelQueueLock(t, ctx, pool, reconcilerApplication, reconciled)

	// Both writes use the real acceptance boundary while the reconciler is
	// waiting on the old organization's aggregate rows. The correction shares
	// the dirty Record; it would block if reconciliation locked that Record
	// before waiting on the aggregate stripe.
	newReceipt, err := submissions.Accept(ctx, scope, content.Command{
		Key:     "new-record",
		Source:  content.Source{CorpusID: c.ID, Namespace: "parallel", RecordKey: "new-record"},
		Content: content.Text{Kind: "text", Text: "new"},
	})
	if err != nil {
		t.Fatalf("new Record acceptance behind held queue counters: %v", err)
	}
	correctionCtx, stopCorrection := context.WithTimeout(ctx, 3*time.Second)
	correction, err := submissions.Accept(correctionCtx, scope, content.Command{
		Key:     "dirty-correction",
		Source:  dirty.Source,
		Content: content.Text{Kind: "text", Text: "corrected"},
	})
	stopCorrection()
	if err != nil {
		t.Fatalf("dirty Record correction waited on the reconciler observation lock: %v", err)
	}
	if correction.RecordID != dirty.RecordID || !correction.NewRevision || newReceipt.RecordID == dirty.RecordID {
		t.Fatalf("acceptance identities new=%+v dirty=%+v", newReceipt, correction)
	}
	evalCtx, stopEval := context.WithTimeout(ctx, 2*time.Second)
	err = (postgres.IngestionEvaluationStore{Pool: pool}).CompleteIngestionEvaluation(evalCtx, org, evalID, "succeeded", nil)
	stopEval()
	if err != nil {
		t.Fatalf("ingestion evaluation completion behind held queue counters: %v", err)
	}
	assertEvaluationPending(true)
	if !parallelQueueReconcilerStillWaiting(t, ctx, pool, reconcilerApplication, reconciled) {
		t.Fatal("reconciler finished before aggregate rows were released")
	}

	if err = pool.QueryRow(ctx, `SELECT count(*) FROM parallel_queue_observations WHERE revision<>applied_revision`).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if revision != 3 {
		t.Fatalf("dirty Record count after accepts and evaluation completion=%d, want 3", revision)
	}
	if _, err = pool.Exec(ctx, `UPDATE queue_backlog_snapshots SET published_at='-infinity'`); err != nil {
		t.Fatal(err)
	}
	if err = snapshots.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	prior, err := snapshots.QueueBacklog(ctx)
	if err != nil {
		t.Fatalf("valid older snapshot unavailable during bounded reconciliation: %v", err)
	}
	for _, status := range prior {
		if status.Queue == "live" && status.Waiting != baselineWaiting {
			t.Fatalf("bounded older totals changed before reconciliation: %+v baseline=%d", status, baselineWaiting)
		}
	}
	if pending, _, err := (postgres.MaterializationStore{Pool: pool}).IngestionBacklog(ctx); err != nil || pending != baselineMetric {
		t.Fatalf("bounded older metric pending=%d baseline=%d err=%v", pending, baselineMetric, err)
	}
	// Advance stored freshness clocks, never the wall clock. A continuously
	// edited dirty Record must not reset the start of its unresolved interval.
	if _, err = pool.Exec(ctx, `UPDATE parallel_queue_observations SET dirty_since=clock_timestamp()-interval '2 minutes' WHERE revision<>applied_revision`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE queue_backlog_snapshots SET observed_at=clock_timestamp()-interval '2 minutes',ingestion_observed_at=clock_timestamp()-interval '2 minutes'`); err != nil {
		t.Fatal(err)
	}
	if _, err = snapshots.QueueBacklog(ctx); err == nil {
		t.Fatal("expired snapshot reported as fresh")
	}
	if _, _, err = (postgres.MaterializationStore{Pool: pool}).IngestionBacklog(ctx); err == nil {
		t.Fatal("expired aggregate reported as fresh")
	}

	if err = blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	blockerReleased = true
	result := <-reconciled
	if result.err != nil {
		t.Fatal(result.err)
	}
	for result.more {
		result.more, result.err = (postgres.QueueSnapshots{Pool: pool}).ReconcileParallelQueue(ctx, 1000)
		if result.err != nil {
			t.Fatal(result.err)
		}
	}

	if err = pool.QueryRow(ctx, `SELECT count(*) FROM parallel_queue_observations WHERE revision<>applied_revision`).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	assertEvaluationPending(false)
	if revision != 0 {
		t.Fatalf("dirty revisions remain after bounded drain: %d", revision)
	}
	if err = snapshots.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	var canonicalPending, canonicalDocuments int64
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM ingestion_receipts WHERE organization=$1 AND route_family='ingestion' AND state='pending'`, org).Scan(&canonicalPending); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM queue_backlog_documents WHERE organization=$1 AND queue='live' AND ready`, org).Scan(&canonicalDocuments); err != nil {
		t.Fatal(err)
	}
	statuses, err := snapshots.QueueBacklog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var liveWaiting, liveIngestion int64
	for _, status := range statuses {
		if status.Queue != "live" {
			continue
		}
		liveWaiting = status.Waiting
		if status.IngestionWaiting == nil {
			t.Fatal("refreshed live snapshot omitted ingestion waiting")
		}
		liveIngestion = *status.IngestionWaiting
	}
	if liveWaiting != baselineWaiting+canonicalDocuments-1 || liveIngestion != baselineIngestion+canonicalDocuments-1 {
		t.Fatalf("snapshot waiting=%d ingestion=%d, canonical documents=%d", liveWaiting, liveIngestion, canonicalDocuments)
	}
	metricPending, _, err := (postgres.MaterializationStore{Pool: pool}).IngestionBacklog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if metricPending != baselineMetric+canonicalPending-1 {
		t.Fatalf("ingestion metric pending=%d, canonical pending receipts=%d", metricPending, canonicalPending)
	}

	if err = journal.SetParallel(ctx, false); err != nil {
		t.Fatal(err)
	}
	parallel = false
}

func waitForParallelQueueLock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, application string, results <-chan parallelQueueReconciliationResult) {
	t.Helper()
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(
			SELECT FROM pg_stat_activity
			WHERE datname=current_database() AND application_name=$1 AND wait_event_type='Lock'
			  AND query ~ 'queue_(backlog|metric)_totals'
		)`, application).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case result := <-results:
			t.Fatalf("reconciler completed before aggregate lock: more=%v err=%v", result.more, result.err)
		default:
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
	}
}

func parallelQueueReconcilerStillWaiting(t *testing.T, ctx context.Context, pool *pgxpool.Pool, application string, results <-chan parallelQueueReconciliationResult) bool {
	t.Helper()
	var waiting bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT FROM pg_stat_activity
		WHERE datname=current_database() AND application_name=$1 AND wait_event_type='Lock'
		  AND query ~ 'queue_(backlog|metric)_totals'
	)`, application).Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-results:
		t.Fatalf("reconciler completed while aggregate rows were held: more=%v err=%v", result.more, result.err)
	default:
	}
	return waiting
}

type parallelQueueTraceExchange struct {
	kind       string // "query" or "batch"
	statements []string
}

type parallelQueueRoundTripTracer struct {
	mu        sync.Mutex
	exchanges []parallelQueueTraceExchange
}

func (tr *parallelQueueRoundTripTracer) reset() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.exchanges = nil
}

func (tr *parallelQueueRoundTripTracer) snapshot() []parallelQueueTraceExchange {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := make([]parallelQueueTraceExchange, len(tr.exchanges))
	copy(out, tr.exchanges)
	return out
}

func (tr *parallelQueueRoundTripTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.exchanges = append(tr.exchanges, parallelQueueTraceExchange{
		kind:       "query",
		statements: []string{d.SQL},
	})
	return ctx
}

func (*parallelQueueRoundTripTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
}

func (tr *parallelQueueRoundTripTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	stmts := make([]string, 0, d.Batch.Len())
	if d.Batch != nil {
		for _, q := range d.Batch.QueuedQueries {
			stmts = append(stmts, q.SQL)
		}
	}
	tr.exchanges = append(tr.exchanges, parallelQueueTraceExchange{
		kind:       "batch",
		statements: stmts,
	})
	return ctx
}

func (*parallelQueueRoundTripTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
}

func (*parallelQueueRoundTripTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {
}

var (
	_ pgx.QueryTracer = (*parallelQueueRoundTripTracer)(nil)
	_ pgx.BatchTracer = (*parallelQueueRoundTripTracer)(nil)
)

type recordedParallelQueueOp struct {
	kind  string // "exec", "query", "query_row", "batch"
	sql   string
	batch *pgx.Batch
}

type fakeParallelQueueRow struct {
	scan func(dest ...any) error
}

func (r fakeParallelQueueRow) Scan(dest ...any) error { return r.scan(dest...) }

type fakeParallelQueueRows struct {
	pgx.Rows
	rows [][]any
	idx  int
}

func (r *fakeParallelQueueRows) Close()        {}
func (r *fakeParallelQueueRows) Err() error    { return nil }
func (r *fakeParallelQueueRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeParallelQueueRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	if len(dest) != len(row) {
		return fmt.Errorf("scan dest len=%d, want %d", len(dest), len(row))
	}
	for i := range dest {
		switch dst := dest[i].(type) {
		case *string:
			*dst = row[i].(string)
		case *int64:
			*dst = row[i].(int64)
		default:
			return fmt.Errorf("unsupported scan dest %T", dest[i])
		}
	}
	return nil
}

type fakeParallelQueueBatchResults struct {
	closeErr error
	closed   bool
}

func (*fakeParallelQueueBatchResults) Exec() (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (*fakeParallelQueueBatchResults) Query() (pgx.Rows, error) { return nil, nil }
func (*fakeParallelQueueBatchResults) QueryRow() pgx.Row        { return nil }
func (r *fakeParallelQueueBatchResults) Close() error {
	r.closed = true
	return r.closeErr
}

type fakeParallelQueueTx struct {
	pgx.Tx
	ops            []recordedParallelQueueOp
	dirtyRows      [][]any
	metricKeyRows  [][]any
	batchErrAt     int // 1-based batch index to fail on Close; 0 = never fail
	batchErr       error
	batchCount     int
	batchResults   []*fakeParallelQueueBatchResults
}

func (tx *fakeParallelQueueTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.ops = append(tx.ops, recordedParallelQueueOp{kind: "exec", sql: sql})
	return pgconn.CommandTag{}, nil
}

func (tx *fakeParallelQueueTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	tx.ops = append(tx.ops, recordedParallelQueueOp{kind: "query_row", sql: sql})
	return fakeParallelQueueRow{scan: func(dest ...any) error {
		*(dest[0].(*bool)) = true
		return nil
	}}
}

func (tx *fakeParallelQueueTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	tx.ops = append(tx.ops, recordedParallelQueueOp{kind: "query", sql: sql})
	if strings.Contains(sql, "FROM parallel_queue_observations") {
		return &fakeParallelQueueRows{rows: tx.dirtyRows}, nil
	}
	if strings.Contains(sql, "FROM queue_metric_items") {
		return &fakeParallelQueueRows{rows: tx.metricKeyRows}, nil
	}
	return &fakeParallelQueueRows{}, nil
}

func (tx *fakeParallelQueueTx) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	tx.batchCount++
	tx.ops = append(tx.ops, recordedParallelQueueOp{kind: "batch", batch: b})
	res := &fakeParallelQueueBatchResults{}
	if tx.batchErrAt == tx.batchCount {
		res.closeErr = tx.batchErr
	}
	tx.batchResults = append(tx.batchResults, res)
	return res
}

// TestParallelQueueReconcilePipelineBatchOrderAndRTT owns the unit-level batch
// pipelining contract for ReconcileParallelQueueTx:
//  1. lockParallelQueueAggregates pipelines all 4 statements into 1 pgx.Batch
//     in exact canonical lock order (queue_backlog_totals (stripe, queue) before
//     queue_metric_totals (source, stripe)), with separate INSERT and FOR UPDATE
//     statements so READ COMMITTED sees freshly inserted rows.
//  2. Canonical observations and backlog reconciliation share 1 pgx.Batch in
//     exact statement order, reducing aggregate+canonical+backlog from 6 RTTs
//     to 2 RTTs (and full reconciliation from 11 to 7 RTTs).
//  3. Any batch error short-circuits immediately before downstream locks run.
func TestParallelQueueReconcilePipelineBatchOrderAndRTT(t *testing.T) {
	t.Parallel()

	t.Run("exact_lock_order_folded_batch_and_rtt_reduction", func(t *testing.T) {
		t.Parallel()
		tx := &fakeParallelQueueTx{
			// Intentionally unsorted so sorting before locking is verified.
			dirtyRows: [][]any{
				{"org-b", "rec-b", int64(2)},
				{"org-a", "rec-a", int64(1)},
			},
			metricKeyRows: [][]any{
				{"ingestion", "org-a", "receipt-1", int64(0)},
			},
		}
		more, err := postgres.ReconcileParallelQueueTx(context.Background(), tx, 10)
		if err != nil {
			t.Fatalf("ReconcileParallelQueueTx failed: %v", err)
		}
		if more {
			t.Fatal("more=true when len(dirty)<limit, want false")
		}
		// Previously: 1 advisory + 1 dirty + 4 aggregate + 1 canonical + 1 backlog + 1 metricKeys + 1 metric + 1 derived = 11 RTTs.
		// Pipelined:  1 advisory + 1 dirty + 1 aggregate + 1 canonical+backlog + 1 metricKeys + 1 metric + 1 derived = 7 RTTs.
		if len(tx.ops) != 7 {
			t.Fatalf("total DB exchanges=%d, want 7 (saved 4 RTTs from 11)", len(tx.ops))
		}
		for i, op := range tx.ops {
			if op.kind == "exec" {
				t.Fatalf("unexpected standalone Exec at op[%d]: %s", i, op.sql)
			}
		}
		for i, res := range tx.batchResults {
			if !res.closed {
				t.Fatalf("batch[%d] results were not closed", i)
			}
		}

		// op[2]: lockParallelQueueAggregates batch — 4 statements in exact order.
		if tx.ops[2].kind != "batch" {
			t.Fatalf("op[2].kind=%q, want batch (lockParallelQueueAggregates)", tx.ops[2].kind)
		}
		lockBatch := tx.ops[2].batch
		if lockBatch.Len() != 4 {
			t.Fatalf("lockParallelQueueAggregates batch len=%d, want 4", lockBatch.Len())
		}
		wantSortedOrgs := []string{"org-a", "org-b"}
		wantSortedRecords := []string{"rec-a", "rec-b"}
		wantSources := []string{"delivery", "evaluation", "ingestion"}

		lockChecks := []struct {
			mustContain []string
			wantArgs    []any
		}{
			{
				mustContain: []string{"INSERT INTO queue_backlog_totals(stripe,queue)", "ORDER BY 1,2 ON CONFLICT DO NOTHING"},
				wantArgs:    []any{wantSortedOrgs},
			},
			{
				mustContain: []string{"SELECT stripe,queue FROM queue_backlog_totals", "ORDER BY stripe,queue FOR UPDATE"},
				wantArgs:    []any{wantSortedOrgs},
			},
			{
				mustContain: []string{"INSERT INTO queue_metric_totals(source,stripe)", "ORDER BY source,2 ON CONFLICT DO NOTHING"},
				wantArgs:    []any{wantSortedOrgs, wantSources},
			},
			{
				mustContain: []string{"SELECT source,stripe FROM queue_metric_totals", "ORDER BY source,stripe FOR UPDATE"},
				wantArgs:    []any{wantSortedOrgs},
			},
		}
		for i, check := range lockChecks {
			q := lockBatch.QueuedQueries[i]
			for _, sub := range check.mustContain {
				if !strings.Contains(q.SQL, sub) {
					t.Errorf("lockBatch[%d] missing %q in SQL:\n%s", i, sub, q.SQL)
				}
			}
			if !reflect.DeepEqual(q.Arguments, check.wantArgs) {
				t.Errorf("lockBatch[%d] args=%#v, want %#v", i, q.Arguments, check.wantArgs)
			}
		}

		// op[3]: folded canonical + backlog batch — 6 statements in exact order.
		if tx.ops[3].kind != "batch" {
			t.Fatalf("op[3].kind=%q, want batch (canonical + backlog)", tx.ops[3].kind)
		}
		obsBatch := tx.ops[3].batch
		if obsBatch.Len() != 6 {
			t.Fatalf("canonical+backlog batch len=%d, want 6", obsBatch.Len())
		}
		obsChecks := [][]string{
			{"INSERT INTO queue_enrichment_records", "ON CONFLICT DO NOTHING"},
			{"FROM queue_enrichment_records", "FOR UPDATE"},
			{"INSERT INTO projection_purge_candidates"},
			{"UPDATE queue_enrichment_records"},
			{"INSERT INTO routing_dirty_records"},
			{"UPDATE queue_backlog_totals", "DELETE FROM queue_backlog_documents", "INSERT INTO queue_backlog_documents", "WHERE TRUE"},
		}
		for i, subs := range obsChecks {
			q := obsBatch.QueuedQueries[i]
			for _, sub := range subs {
				if !strings.Contains(q.SQL, sub) {
					t.Errorf("canonical+backlog batch[%d] missing %q in SQL:\n%s", i, sub, q.SQL)
				}
			}
			if !reflect.DeepEqual(q.Arguments, []any{wantSortedOrgs, wantSortedRecords}) {
				t.Errorf("canonical+backlog batch[%d] args=%#v, want [%#v %#v]", i, q.Arguments, wantSortedOrgs, wantSortedRecords)
			}
		}

		// op[4]: collectParallelQueueMetricKeys, op[5]: metric batch, op[6]: derived batch.
		if tx.ops[4].kind != "query" || !strings.Contains(tx.ops[4].sql, "FROM queue_metric_items") {
			t.Fatalf("op[4] unexpected: kind=%q sql=%s", tx.ops[4].kind, tx.ops[4].sql)
		}
		if tx.ops[5].kind != "batch" || tx.ops[5].batch.Len() != 1 {
			t.Fatalf("op[5] unexpected metric batch: kind=%q", tx.ops[5].kind)
		}
		if tx.ops[6].kind != "batch" || tx.ops[6].batch.Len() < 3 {
			t.Fatalf("op[6] unexpected derived batch: kind=%q", tx.ops[6].kind)
		}
	})

	t.Run("aggregate_lock_batch_error_stops_before_observation_batch", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("aggregate lock failed")
		tx := &fakeParallelQueueTx{
			dirtyRows:  [][]any{{"org-a", "rec-a", int64(1)}},
			batchErrAt: 1,
			batchErr:   boom,
		}
		_, err := postgres.ReconcileParallelQueueTx(context.Background(), tx, 10)
		if !errors.Is(err, boom) {
			t.Fatalf("err=%v, want %v", err, boom)
		}
		if tx.batchCount != 1 {
			t.Fatalf("batchCount=%d, want 1 (must not send canonical+backlog after lock failure)", tx.batchCount)
		}
	})

	t.Run("canonical_backlog_batch_error_stops_before_metrics", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("canonical+backlog failed")
		tx := &fakeParallelQueueTx{
			dirtyRows:  [][]any{{"org-a", "rec-a", int64(1)}},
			batchErrAt: 2,
			batchErr:   boom,
		}
		_, err := postgres.ReconcileParallelQueueTx(context.Background(), tx, 10)
		if !errors.Is(err, boom) {
			t.Fatalf("err=%v, want %v", err, boom)
		}
		if tx.batchCount != 2 || len(tx.ops) != 4 {
			t.Fatalf("batchCount=%d ops=%d, want 2 batches / 4 ops (must not query metric keys)", tx.batchCount, len(tx.ops))
		}
	})
}

// TestParallelQueueReconcilePipelineRTTAndFreshStripeVisibility verifies on
// real PostgreSQL that:
//  1. ReconcileParallelQueueTx executes lockParallelQueueAggregates in 1 batch
//     RTT (4 statements) and canonical+backlog in 1 batch RTT (6 statements),
//     for 7 total exchanges inside the transaction (down from 11).
//  2. Under READ COMMITTED, the pipelined SELECT ... FOR UPDATE statements see
//     brand-new stripe rows inserted by the preceding INSERT ... ON CONFLICT DO
//     NOTHING statements in the same pgx.Batch, and accurately reconcile totals.
func TestParallelQueueReconcilePipelineRTTAndFreshStripeVisibility(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := postgres.AdapterPoolConfig(t, ctx)
	tracer := &parallelQueueRoundTripTracer{}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// Drain any pre-existing dirty observations so our traced reconcile sees
	// only the two organizations seeded below.
	snapshots := postgres.QueueSnapshots{Pool: pool}
	for {
		more, err := snapshots.ReconcileParallelQueue(ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}

	// Pick two organizations on distinct stripes. Whenever those stripes have
	// zero pending rows (always on isolated DBs and fresh shared DBs), remove
	// their aggregate rows right before reconciling so lockParallelQueueAggregates
	// must INSERT them and immediately lock them via SELECT ... FOR UPDATE in
	// the same pgx.Batch under READ COMMITTED.
	orgs, stripes, idle := findDistinctParallelQueueOrgs(t, ctx, pool, 2, fmt.Sprintf("pq-rtt-%d", time.Now().UnixNano()))
	journal := postgres.JournalStore{Pool: pool}
	if err := journal.SetParallel(ctx, true); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := journal.SetParallel(context.Background(), false); err != nil {
			t.Logf("restore legacy journal mode: %v", err)
		}
	}()

	baselineBacklogPending := make([]int64, len(stripes))
	baselineBacklogIngestion := make([]int64, len(stripes))
	baselineMetricIngestion := make([]int64, len(stripes))
	for i, stripe := range stripes {
		_ = pool.QueryRow(ctx, `SELECT coalesce(sum(pending),0),coalesce(sum(ingestion_pending),0) FROM queue_backlog_totals WHERE stripe=$1 AND queue='live'`, stripe).Scan(&baselineBacklogPending[i], &baselineBacklogIngestion[i])
		_ = pool.QueryRow(ctx, `SELECT coalesce(sum(pending),0) FROM queue_metric_totals WHERE stripe=$1 AND source='ingestion'`, stripe).Scan(&baselineMetricIngestion[i])
	}

	corpora := postgres.Store{Pool: pool}
	submissions := postgres.SubmissionStore{Pool: pool}
	recordIDs := make([]string, len(orgs))
	for i, org := range orgs {
		c, _, err := corpora.Create(ctx, org, corpus.CreateInput{Key: "pq-rtt", Name: "PQ RTT"})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := submissions.Accept(ctx, corpus.Scope{Organization: org, Corpora: []string{c.ID}}, content.Command{
			Key:     fmt.Sprintf("rec-%d", i),
			Source:  content.Source{CorpusID: c.ID, Namespace: "pq", RecordKey: fmt.Sprintf("rec-%d", i)},
			Content: content.Text{Kind: "text", Text: fmt.Sprintf("hello %d", i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		recordIDs[i] = receipt.RecordID
	}

	if idle {
		// Remove the untouched aggregate stripe rows so lockParallelQueueAggregates
		// must INSERT them and then immediately lock them via SELECT ... FOR UPDATE
		// in the same pgx.Batch under READ COMMITTED.
		if _, err := pool.Exec(ctx, `DELETE FROM queue_backlog_totals WHERE stripe=ANY($1::int[]) AND pending=0 AND ingestion_pending=0`, stripes); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM queue_metric_totals WHERE stripe=ANY($1::int[]) AND pending=0 AND erroring=0`, stripes); err != nil {
			t.Fatal(err)
		}
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	tracer.reset()
	more, err := postgres.ReconcileParallelQueueTx(ctx, tx, 10)
	if err != nil {
		t.Fatalf("ReconcileParallelQueueTx: %v", err)
	}
	exchanges := tracer.snapshot()
	if more {
		t.Fatal("more=true after draining 2 dirty records with limit 10")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if len(exchanges) != 7 {
		t.Fatalf("real-PG exchanges=%d, want 7 (1 advisory + 1 dirty + 1 lock batch + 1 canonical+backlog batch + 1 metricKeys + 1 metric batch + 1 derived batch); got=%+v", len(exchanges), exchanges)
	}
	if exchanges[2].kind != "batch" || len(exchanges[2].statements) != 4 {
		t.Fatalf("exchange[2]=%+v, want 4-statement aggregate lock batch", exchanges[2])
	}
	if !strings.Contains(exchanges[2].statements[0], "INSERT INTO queue_backlog_totals") ||
		!strings.Contains(exchanges[2].statements[1], "SELECT stripe,queue FROM queue_backlog_totals") ||
		!strings.Contains(exchanges[2].statements[2], "INSERT INTO queue_metric_totals") ||
		!strings.Contains(exchanges[2].statements[3], "SELECT source,stripe FROM queue_metric_totals") {
		t.Fatalf("unexpected aggregate lock batch statement order: %+v", exchanges[2].statements)
	}
	if exchanges[3].kind != "batch" || len(exchanges[3].statements) != 6 {
		t.Fatalf("exchange[3]=%+v, want 6-statement canonical+backlog batch", exchanges[3])
	}
	if !strings.Contains(exchanges[3].statements[0], "INSERT INTO queue_enrichment_records") ||
		!strings.Contains(exchanges[3].statements[5], "UPDATE queue_backlog_totals") {
		t.Fatalf("unexpected canonical+backlog batch order: %+v", exchanges[3].statements)
	}

	// Verify stripe rows exist, were visible to FOR UPDATE, and advanced by +1.
	for i, stripe := range stripes {
		var livePending, liveIngestion int64
		if err := pool.QueryRow(ctx, `SELECT pending,ingestion_pending FROM queue_backlog_totals WHERE stripe=$1 AND queue='live'`, stripe).Scan(&livePending, &liveIngestion); err != nil {
			t.Fatalf("stripe %d live backlog row missing after fresh insert: %v", stripe, err)
		}
		if livePending != baselineBacklogPending[i]+1 || liveIngestion != baselineBacklogIngestion[i]+1 {
			t.Fatalf("stripe %d (org %s) live totals=(%d,%d), want (%d,%d)", stripe, orgs[i], livePending, liveIngestion, baselineBacklogPending[i]+1, baselineBacklogIngestion[i]+1)
		}
		var bulkRows int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM queue_backlog_totals WHERE stripe=$1 AND queue='bulk'`, stripe).Scan(&bulkRows); err != nil || bulkRows != 1 {
			t.Fatalf("stripe %d bulk row count=%d err=%v, want 1", stripe, bulkRows, err)
		}
		var metricRowCount int
		var ingestionPending int64
		if err := pool.QueryRow(ctx, `SELECT count(*), coalesce(sum(pending) FILTER (WHERE source='ingestion'),0) FROM queue_metric_totals WHERE stripe=$1`, stripe).Scan(&metricRowCount, &ingestionPending); err != nil {
			t.Fatalf("stripe %d metric rows missing: %v", stripe, err)
		}
		if metricRowCount != 3 || ingestionPending != baselineMetricIngestion[i]+1 {
			t.Fatalf("stripe %d metric rows=%d ingestion_pending=%d, want 3 and %d", stripe, metricRowCount, ingestionPending, baselineMetricIngestion[i]+1)
		}
		var rev, applied int64
		if err := pool.QueryRow(ctx, `SELECT revision,applied_revision FROM parallel_queue_observations WHERE organization=$1 AND record_id=$2`, orgs[i], recordIDs[i]).Scan(&rev, &applied); err != nil {
			t.Fatal(err)
		}
		if rev == 0 || rev != applied {
			t.Fatalf("org %s record %s dirty state rev=%d applied=%d, want reconciled", orgs[i], recordIDs[i], rev, applied)
		}
	}
}

// TestParallelQueueLockOrderAndNoDeadlockUnderContention proves two real-PG
// lock contracts for the pipelined aggregate lock batch:
//  1. While blocked waiting on queue_backlog_totals, the pipelined batch has
//     NOT locked queue_metric_totals (verified via FOR UPDATE NOWAIT from an
//     independent session).
//  2. Multi-stripe concurrent contention between canonical stripe lockers,
//     parallel producers, and bounded reconcilers produces zero 40P01 deadlocks
//     and converges to exact backlog/metric total parity.
func TestParallelQueueLockOrderAndNoDeadlockUnderContention(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool := adapterPool(t, ctx)
	snapshots := postgres.QueueSnapshots{Pool: pool}
	for {
		more, err := snapshots.ReconcileParallelQueue(ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}

	orgs, stripes, _ := findDistinctParallelQueueOrgs(t, ctx, pool, 4, fmt.Sprintf("pq-lock-%d", time.Now().UnixNano()))
	var baselineBacklogPending, baselineBacklogIngestion, baselineMetricIngestion int64
	if err := pool.QueryRow(ctx, `SELECT coalesce(sum(pending),0),coalesce(sum(ingestion_pending),0) FROM queue_backlog_totals WHERE stripe=ANY($1::int[]) AND queue='live'`, stripes).Scan(&baselineBacklogPending, &baselineBacklogIngestion); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT coalesce(sum(pending),0) FROM queue_metric_totals WHERE stripe=ANY($1::int[]) AND source='ingestion'`, stripes).Scan(&baselineMetricIngestion); err != nil {
		t.Fatal(err)
	}
	journal := postgres.JournalStore{Pool: pool}
	if err := journal.SetParallel(ctx, true); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := journal.SetParallel(context.Background(), false); err != nil {
			t.Logf("restore legacy journal mode: %v", err)
		}
	}()

	corpora := postgres.Store{Pool: pool}
	submissions := postgres.SubmissionStore{Pool: pool}
	scopes := make([]corpus.Scope, len(orgs))
	corpusIDs := make([]string, len(orgs))
	for i, org := range orgs {
		c, _, err := corpora.Create(ctx, org, corpus.CreateInput{Key: "pq-lock", Name: "PQ Lock"})
		if err != nil {
			t.Fatal(err)
		}
		scopes[i] = corpus.Scope{Organization: org, Corpora: []string{c.ID}}
		corpusIDs[i] = c.ID
	}

	// --- Part 1: Prove queue_backlog_totals is locked before queue_metric_totals ---
	if _, err := submissions.Accept(ctx, scopes[0], content.Command{
		Key:     "order-seed-0",
		Source:  content.Source{CorpusID: corpusIDs[0], Namespace: "lock", RecordKey: "order-seed-0"},
		Content: content.Text{Kind: "text", Text: "seed"},
	}); err != nil {
		t.Fatal(err)
	}
	// Seed stripe rows so blocker can hold queue_backlog_totals before the drain.
	if _, err := pool.Exec(ctx, `INSERT INTO queue_backlog_totals(stripe,queue) VALUES($1,'live'),($1,'bulk') ON CONFLICT DO NOTHING`, stripes[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO queue_metric_totals(source,stripe) VALUES('delivery',$1),('evaluation',$1),('ingestion',$1) ON CONFLICT DO NOTHING`, stripes[0]); err != nil {
		t.Fatal(err)
	}

	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	blockerDone := false
	defer func() {
		if !blockerDone {
			_ = blocker.Rollback(context.Background())
		}
	}()
	// Lock ONLY queue_backlog_totals (NOT queue_metric_totals).
	rows, err := blocker.Query(ctx, `SELECT queue FROM queue_backlog_totals WHERE stripe=$1 ORDER BY queue FOR UPDATE`, stripes[0])
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()

	recCfg := pool.Config().Copy()
	recCfg.MaxConns = 1
	if recCfg.ConnConfig.RuntimeParams == nil {
		recCfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	const recApp = "parallel-queue-lock-order-reconciler"
	recCfg.ConnConfig.RuntimeParams["application_name"] = recApp
	recPool, err := pgxpool.NewWithConfig(ctx, recCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !blockerDone {
			_ = blocker.Rollback(context.Background())
			blockerDone = true
		}
		recPool.Close()
	}()

	recDone := make(chan parallelQueueReconciliationResult, 1)
	go func() {
		more, err := (postgres.QueueSnapshots{Pool: recPool}).ReconcileParallelQueue(ctx, 10)
		recDone <- parallelQueueReconciliationResult{more: more, err: err}
	}()
	waitForParallelQueueLock(t, ctx, pool, recApp, recDone)

	// While the reconciler's pipelined batch is blocked on queue_backlog_totals,
	// queue_metric_totals MUST still be unlocked (NOWAIT succeeds immediately).
	probeTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var lockedMetrics int
	metricRows, err := probeTx.Query(ctx, `SELECT source FROM queue_metric_totals WHERE stripe=$1 ORDER BY source FOR UPDATE NOWAIT`, stripes[0])
	if err != nil {
		_ = probeTx.Rollback(ctx)
		t.Fatalf("queue_metric_totals was already locked while reconciler waited on queue_backlog_totals: %v", err)
	}
	for metricRows.Next() {
		lockedMetrics++
	}
	metricRows.Close()
	if err := metricRows.Err(); err != nil {
		_ = probeTx.Rollback(ctx)
		t.Fatal(err)
	}
	if lockedMetrics != 3 {
		_ = probeTx.Rollback(ctx)
		t.Fatalf("NOWAIT locked %d metric rows, want 3", lockedMetrics)
	}
	if err := probeTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	blockerDone = true
	if res := <-recDone; res.err != nil {
		t.Fatalf("reconciler failed after blocker release: %v", res.err)
	}

	// --- Part 2: Multi-stripe concurrent contention (zero 40P01 deadlocks) ---
	// Seed stripe rows for all 4 orgs so contenders can lock every stripe in
	// canonical order alongside concurrent producers and bounded drains.
	for _, stripe := range stripes {
		if _, err := pool.Exec(ctx, `INSERT INTO queue_backlog_totals(stripe,queue) VALUES($1,'live'),($1,'bulk') ON CONFLICT DO NOTHING`, stripe); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO queue_metric_totals(source,stripe) VALUES('delivery',$1),('evaluation',$1),('ingestion',$1) ON CONFLICT DO NOTHING`, stripe); err != nil {
			t.Fatal(err)
		}
	}

	const recordsPerOrg = 4
	const contenderRounds = 25
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	stopContenders := make(chan struct{})

	// Contenders acquire the same aggregate stripe rows in canonical order
	// (queue_backlog_totals by (stripe, queue), then queue_metric_totals by (source, stripe)).
	for cIdx := range 2 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for round := range contenderRounds {
				select {
				case <-stopContenders:
					return
				default:
				}
				tx, err := pool.Begin(ctx)
				if err != nil {
					errCh <- fmt.Errorf("contender %d round %d begin: %w", id, round, err)
					return
				}
				b := &pgx.Batch{}
				b.Queue(`SELECT stripe,queue FROM queue_backlog_totals WHERE stripe=ANY($1::int[]) ORDER BY stripe,queue FOR UPDATE`, stripes)
				b.Queue(`SELECT source,stripe FROM queue_metric_totals WHERE stripe=ANY($1::int[]) ORDER BY source,stripe FOR UPDATE`, stripes)
				if err := tx.SendBatch(ctx, b).Close(); err != nil {
					_ = tx.Rollback(ctx)
					errCh <- fmt.Errorf("contender %d round %d lock: %w", id, round, err)
					return
				}
				if err := tx.Commit(ctx); err != nil {
					errCh <- fmt.Errorf("contender %d round %d commit: %w", id, round, err)
					return
				}
			}
		}(cIdx)
	}

	// Reconciler goroutine continuously drains small multi-stripe batches.
	recLoopDone := make(chan struct{})
	go func() {
		defer close(recLoopDone)
		for {
			select {
			case <-stopContenders:
				return
			default:
			}
			if _, err := snapshots.ReconcileParallelQueue(ctx, 2); err != nil {
				errCh <- fmt.Errorf("concurrent reconciler: %w", err)
				return
			}
		}
	}()

	// Producers submit records across all 4 distinct-stripe organizations.
	var prodWG sync.WaitGroup
	for orgIdx := range orgs {
		prodWG.Add(1)
		go func(i int) {
			defer prodWG.Done()
			for r := range recordsPerOrg {
				key := fmt.Sprintf("stress-%d-%d", i, r)
				if _, err := submissions.Accept(ctx, scopes[i], content.Command{
					Key:     key,
					Source:  content.Source{CorpusID: corpusIDs[i], Namespace: "stress", RecordKey: key},
					Content: content.Text{Kind: "text", Text: key},
				}); err != nil {
					errCh <- fmt.Errorf("producer org %d rec %d: %w", i, r, err)
					return
				}
			}
		}(orgIdx)
	}
	prodWG.Wait()
	close(stopContenders)
	wg.Wait()
	<-recLoopDone
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Final bounded drain to zero dirty revisions.
	for {
		more, err := snapshots.ReconcileParallelQueue(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		if !more {
			break
		}
	}

	var remainingDirty int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM parallel_queue_observations WHERE organization=ANY($1::text[]) AND revision<>applied_revision`, orgs).Scan(&remainingDirty); err != nil {
		t.Fatal(err)
	}
	if remainingDirty != 0 {
		t.Fatalf("remaining dirty rows=%d, want 0", remainingDirty)
	}
	// Total records added across the 4 orgs: 1 from Part 1 (orgs[0]) + 4*recordsPerOrg.
	wantDelta := int64(1 + len(orgs)*recordsPerOrg)
	var backlogPending, backlogIngestion, metricIngestion int64
	if err := pool.QueryRow(ctx, `SELECT coalesce(sum(pending),0),coalesce(sum(ingestion_pending),0) FROM queue_backlog_totals WHERE stripe=ANY($1::int[]) AND queue='live'`, stripes).Scan(&backlogPending, &backlogIngestion); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT coalesce(sum(pending),0) FROM queue_metric_totals WHERE stripe=ANY($1::int[]) AND source='ingestion'`, stripes).Scan(&metricIngestion); err != nil {
		t.Fatal(err)
	}
	if backlogPending-baselineBacklogPending != wantDelta || backlogIngestion-baselineBacklogIngestion != wantDelta || metricIngestion-baselineMetricIngestion != wantDelta {
		t.Fatalf("totals delta mismatch after concurrent contention: backlog=(%d,%d) metric=%d, want %d",
			backlogPending-baselineBacklogPending, backlogIngestion-baselineBacklogIngestion, metricIngestion-baselineMetricIngestion, wantDelta)
	}
}

func findDistinctParallelQueueOrgs(t testing.TB, ctx context.Context, pool *pgxpool.Pool, count int, prefix string) ([]string, []int32, bool) {
	t.Helper()
	var used []int32
	rows, err := pool.Query(ctx, `SELECT stripe FROM queue_backlog_totals WHERE pending<>0 OR ingestion_pending<>0
 UNION SELECT stripe FROM queue_metric_totals WHERE pending<>0 OR erroring<>0`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s int32
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		used = append(used, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	pick := func(exclude []int32) ([]string, []int32) {
		rows, err := pool.Query(ctx, `SELECT org, stripe FROM (
 SELECT DISTINCT ON (stripe) ($1 || '-' || g::text) AS org,
  (hashtextextended($1 || '-' || g::text, 0) & 63)::integer AS stripe
 FROM generate_series(0, 511) g
 WHERE NOT ((hashtextextended($1 || '-' || g::text, 0) & 63)::integer = ANY(COALESCE($2::int[], '{}'::int[])))
 ORDER BY stripe, g
) s ORDER BY stripe LIMIT $3`, prefix, exclude, count)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		orgs := make([]string, 0, count)
		stripes := make([]int32, 0, count)
		for rows.Next() {
			var org string
			var stripe int32
			if err := rows.Scan(&org, &stripe); err != nil {
				t.Fatal(err)
			}
			orgs = append(orgs, org)
			stripes = append(stripes, stripe)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return orgs, stripes
	}

	if orgs, stripes := pick(used); len(orgs) == count {
		return orgs, stripes, true
	}
	orgs, stripes := pick(nil)
	if len(orgs) < count {
		t.Fatalf("found only %d distinct stripes, want %d", len(orgs), count)
	}
	return orgs, stripes, false
}

func BenchmarkParallelQueueReconcile(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool := adapterPool(b, ctx)

	snapshots := postgres.QueueSnapshots{Pool: pool}
	for {
		more, err := snapshots.ReconcileParallelQueue(ctx, 1000)
		if err != nil {
			b.Fatal(err)
		}
		if !more {
			break
		}
	}

	orgs, _, _ := findDistinctParallelQueueOrgs(b, ctx, pool, 4, fmt.Sprintf("pq-bench-%d", time.Now().UnixNano()))
	journal := postgres.JournalStore{Pool: pool}
	if err := journal.SetParallel(ctx, true); err != nil {
		b.Fatal(err)
	}
	defer func() { _ = journal.SetParallel(context.Background(), false) }()

	corpora := postgres.Store{Pool: pool}
	submissions := postgres.SubmissionStore{Pool: pool}
	recordIDs := make([]string, 0, len(orgs)*2)
	recordOrgs := make([]string, 0, len(orgs)*2)
	for i, org := range orgs {
		c, _, err := corpora.Create(ctx, org, corpus.CreateInput{Key: "pq-bench", Name: "PQ Bench"})
		if err != nil {
			b.Fatal(err)
		}
		for r := range 2 {
			key := fmt.Sprintf("bench-%d-%d", i, r)
			rec, err := submissions.Accept(ctx, corpus.Scope{Organization: org, Corpora: []string{c.ID}}, content.Command{
				Key:     key,
				Source:  content.Source{CorpusID: c.ID, Namespace: "bench", RecordKey: key},
				Content: content.Text{Kind: "text", Text: key},
			})
			if err != nil {
				b.Fatal(err)
			}
			recordOrgs = append(recordOrgs, org)
			recordIDs = append(recordIDs, rec.RecordID)
		}
	}

	// Warm initial reconcile so stripe rows and observations exist cleanly.
	if _, err := snapshots.ReconcileParallelQueue(ctx, 100); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if _, err := pool.Exec(ctx, `UPDATE parallel_queue_observations
 SET revision=revision+1
 WHERE (organization,record_id) IN (SELECT * FROM unnest($1::text[],$2::text[]))`, recordOrgs, recordIDs); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		tx, err := pool.Begin(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := postgres.ReconcileParallelQueueTx(ctx, tx, 100); err != nil {
			_ = tx.Rollback(ctx)
			b.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
