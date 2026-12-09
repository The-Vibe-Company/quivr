package postgres

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Owns PostgreSQL query/batch dependency counting via pgx tracer hooks without
// requiring OTLP export or a live database.
func TestAttachDependencyMetricsCountsQueriesAndBatches(t *testing.T) {
	t.Parallel()
	cfg, err := pgxpool.ParseConfig("postgres://localhost/bench?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	metrics := telemetry.NewDependencyMetrics()
	AttachDependencyMetrics(cfg, metrics)

	qt, ok := cfg.ConnConfig.Tracer.(pgx.QueryTracer)
	if !ok {
		t.Fatalf("expected pgx.QueryTracer, got %T", cfg.ConnConfig.Tracer)
	}
	bt, ok := cfg.ConnConfig.Tracer.(pgx.BatchTracer)
	if !ok {
		t.Fatalf("expected pgx.BatchTracer, got %T", cfg.ConnConfig.Tracer)
	}

	ctx := context.Background()
	qCtx := qt.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	qt.TraceQueryEnd(qCtx, nil, pgx.TraceQueryEndData{})
	qCtx = qt.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT 2"})
	qt.TraceQueryEnd(qCtx, nil, pgx.TraceQueryEndData{})

	bCtx := bt.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{})
	bt.TraceBatchQuery(bCtx, nil, pgx.TraceBatchQueryData{SQL: "SELECT 3"})
	bt.TraceBatchQuery(bCtx, nil, pgx.TraceBatchQueryData{SQL: "SELECT 4"})
	bt.TraceBatchEnd(bCtx, nil, pgx.TraceBatchEndData{})

	var b strings.Builder
	metrics.Write(&b)
	text := b.String()
	for _, want := range []string{
		`quivr_dependency_calls_total{dependency="postgres",protocol="wire",operation="query"} 2`,
		`quivr_dependency_calls_total{dependency="postgres",protocol="wire",operation="batch"} 1`,
		`quivr_dependency_calls_total{dependency="postgres",protocol="wire",operation="batch_query"} 2`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in\n%s", want, text)
		}
	}
}

// The PGX callbacks own the production grouping used in the slow derive log.
// A batch with a lock is charged once, even if it contains several statements.
func TestDeriveTimingGroupsPGXWork(t *testing.T) {
	// This test replaces the process-wide default logger.
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	cfg, err := pgxpool.ParseConfig("postgres://localhost/bench?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	AttachDependencyMetrics(cfg, telemetry.NewDependencyMetrics())
	query := cfg.ConnConfig.Tracer.(pgx.QueryTracer)
	batch := cfg.ConnConfig.Tracer.(pgx.BatchTracer)
	acquire := cfg.ConnConfig.Tracer.(pgxpool.AcquireTracer)
	ctx, timing := telemetry.StartDeriveTiming(t.Context())
	q := acquire.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
	acquire.TraceAcquireEnd(q, nil, pgxpool.TraceAcquireEndData{Err: context.DeadlineExceeded})
	for _, sql := range []string{"SELECT 'private-statement-marker'", "SELECT pg_advisory_xact_lock($1)", "COMMIT"} {
		q = query.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: sql})
		query.TraceQueryEnd(q, nil, pgx.TraceQueryEndData{})
	}
	for sql, tag := range map[string]string{
		"WITH item AS (SELECT 1 AS id) SELECT id FROM item":                     "SELECT 1",
		"WITH item AS (SELECT 1 AS id) INSERT INTO records SELECT id FROM item": "INSERT 0 1",
	} {
		q = query.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: sql})
		query.TraceQueryEnd(q, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag(tag)})
	}
	for _, lock := range []string{"select id from records for update", "SELECT pg_TRY_advisory_xact_lock($1)"} {
		b := &pgx.Batch{}
		b.Queue("SELECT 1")
		b.Queue(lock)
		q = batch.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{Batch: b})
		batch.TraceBatchEnd(q, nil, pgx.TraceBatchEndData{})
	}
	timing.Log(ctx, "receipt", 8, true)
	var event struct {
		Substeps map[string]struct{ Count int }
	}
	if err := json.Unmarshal([]byte(logs.String()), &event); err != nil {
		t.Fatal(err)
	}
	for group, want := range map[string]int{"pool_acquire": 1, "sql_read": 2, "sql_write": 1, "sql_advisory_lock": 1, "sql_commit": 1} {
		if got := event.Substeps[group].Count; got != want {
			t.Errorf("%s count = %d, want %d: %s", group, got, want, &logs)
		}
	}
	if got := event.Substeps["sql_batch_with_lock"].Count; got != 2 {
		t.Errorf("locking batch count = %d, want 2: %s", got, &logs)
	}
	if strings.Contains(logs.String(), "private-statement-marker") {
		t.Fatalf("derive log exposed SQL: %s", &logs)
	}
}
