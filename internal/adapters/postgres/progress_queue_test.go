package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A progress writer that reads the journal mode first to mark a revision and
// then to apply counters must see the same mode in both statements. Pause it
// on an aggregate row between those decisions and try the cutover lock.
func TestProgressHoldsJournalModeThroughQueueObservation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	seedQueueCorpus(t, ctx, pool, "progress")
	seedQueueRecord(t, ctx, pool, "progress", "record", "version", "text", "blocked", 1, true)
	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(context.Background())
	const stripe = `(hashtextextended('progress',0)&63)::integer`
	if _, err = pool.Exec(ctx, `INSERT INTO queue_backlog_totals(stripe,queue) VALUES (`+stripe+`,'live') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = hold.QueryRow(ctx, `SELECT pending FROM queue_backlog_totals WHERE stripe=`+stripe+` AND queue='live' FOR UPDATE`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected an empty stripe, got %d: %v", count, err)
	}

	done := make(chan error, 1)
	go func() {
		done <- (EmbeddingStore{Pool: pool}).EnrichmentProgress(ctx, "progress", "version", "running", "")
	}()
	CheckQueueWriterMode(t, ctx, pool, hold, done)
	if err = hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT t.pending FROM queue_backlog_totals t JOIN queue_backlog_documents d ON d.queue=t.queue
 WHERE t.stripe=`+stripe+` AND t.queue='live' AND d.organization='progress' AND d.record_id='record' AND d.document_id='version'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("running version missing from live backlog: %d, %v", count, err)
	}
}

// CheckQueueWriterMode waits for a writer to reach a queue row held by
// this test and checks that a journal switch cannot split its observations.
func CheckQueueWriterMode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, hold pgx.Tx, done <-chan error) {
	t.Helper()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity
 WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, int32(hold.Conn().PgConn().PID())).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("writer finished before observing the queue: %v", err)
		default:
		}
	}
	var canSwitch bool
	if err := hold.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, journalModeLock).Scan(&canSwitch); err != nil {
		t.Fatal(err)
	}
	if canSwitch {
		t.Error("journal mode could change while a writer was observing the queue")
	}
}
