package postgres

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// attemptStatements counts the statements that touch attempt rows.
type attemptStatements struct{ n atomic.Int64 }

func (a *attemptStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "queue_document_attempts") {
		a.n.Add(1)
	}
	return ctx
}

func (a *attemptStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// trackerTestPool is a migrated database of its own with a 16-connection pool
// that counts attempt statements.
func trackerTestPool(t testing.TB, ctx context.Context) (*pgxpool.Pool, *attemptStatements) {
	t.Helper()
	base := queueWorkPool(t, ctx)
	if err := Migrate(ctx, base); err != nil {
		t.Fatal(err)
	}
	config := base.Config().Copy()
	config.MaxConns = 16
	counter := &attemptStatements{}
	config.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, counter
}

// Owns the lane's statement contract without a database: requests queued
// behind an in-flight statement share the next one, each caller gets its own
// item's result, a repeated item never shares a statement (one upsert cannot
// affect a row twice), and a request withdrawn while queued is never sent.
func TestAttemptLaneCoalescesDistinctItemsAndWithdrawsCanceled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	entered, hold := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var flushed [][]string
	lane := &attemptLane[string]{timeout: time.Second, flush: func(_ context.Context, items []string) []laneResult {
		mu.Lock()
		flushed = append(flushed, slices.Sorted(slices.Values(items))) // arrival order across callers is not part of the contract
		first := len(flushed) == 1
		mu.Unlock()
		if first {
			close(entered)
			<-hold
		}
		out := make([]laneResult, len(items))
		for i, item := range items {
			out[i].token = int64(len(item))
		}
		return out
	}}
	type outcome struct {
		item  string
		token int64
		err   error
	}
	results := make(chan outcome, 8)
	submit := func(ctx context.Context, item string) {
		go func() {
			result := lane.do(ctx, item)
			results <- outcome{item, result.token, result.err}
		}()
	}
	submit(ctx, "x")
	<-entered
	withdrawn, withdraw := context.WithCancel(ctx)
	for _, item := range []string{"aa", "aa", "bbb"} {
		submit(ctx, item)
	}
	submit(withdrawn, "cccc")
	queued := func(n int) {
		for {
			lane.mu.Lock()
			got := len(lane.queue)
			lane.mu.Unlock()
			if got == n {
				return
			}
			if ctx.Err() != nil {
				t.Fatalf("lane queue = %d requests, want %d", got, n)
			}
			runtime.Gosched()
		}
	}
	queued(4)
	withdraw()
	if out := <-results; out.item != "cccc" || !errors.Is(out.err, context.Canceled) {
		t.Fatalf("withdrawn request = %+v, want cccc canceled before it was sent", out)
	}
	queued(3)
	close(hold)
	for range 4 {
		out := <-results
		if out.err != nil || out.token != int64(len(out.item)) {
			t.Fatalf("request %q = token %d, err %v; want its own result %d", out.item, out.token, out.err, len(out.item))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := [][]string{{"x"}, {"aa", "bbb"}, {"aa"}}
	if fmt.Sprint(flushed) != fmt.Sprint(want) {
		t.Fatalf("statements = %v, want %v", flushed, want)
	}
}

// Owns per-row fencing under coalescing on real PostgreSQL: concurrent Track
// calls of one tracker each hold their own row and token, one renewal
// statement extends every held lease and drops only the one another attempt
// took over, and the shared releases delete exactly the rows still owned.
func TestQueueTrackerCoalescedAttemptsKeepTheirOwnRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, counter := trackerTestPool(t, ctx)
	// A long lease keeps the renewal ticker out of the test; renewOnce runs it.
	tracker := NewQueueTracker(pool, time.Minute)
	const workers = 48
	finish := make(chan struct{})
	var started sync.WaitGroup
	started.Add(workers)
	done := make(chan error, workers)
	for i := range workers {
		go func() {
			done <- tracker.Track(ctx, "coalesced", "operation", "op", fmt.Sprintf("v%02d", i), func(context.Context) error {
				started.Done()
				<-finish
				return nil
			})
		}()
	}
	started.Wait()
	attempts := tracker.attempts
	attempts.mu.Lock()
	held := map[string]*trackedAttempt{}
	for a := range attempts.tracked {
		held[a.held.key.documentID] = a
	}
	attempts.mu.Unlock()
	rows, err := pool.Query(ctx, `SELECT document_id,token,lease_until FROM queue_document_attempts WHERE organization='coalesced'`)
	if err != nil {
		t.Fatal(err)
	}
	claimed, latest := 0, time.Time{}
	for rows.Next() {
		var document string
		var token int64
		var until time.Time
		if err := rows.Scan(&document, &token, &until); err != nil {
			t.Fatal(err)
		}
		if a := held[document]; a == nil || a.held.token != token {
			t.Fatalf("row %s has token %d, want the token its Track call holds (%v)", document, token, a)
		}
		claimed++
		if until.After(latest) {
			latest = until
		}
	}
	if err := rows.Err(); err != nil || claimed != workers || len(held) != workers {
		t.Fatalf("held rows = %d, tracked attempts = %d, err %v; want %d of each", claimed, len(held), err, workers)
	}
	if _, err := pool.Exec(ctx, `UPDATE queue_document_attempts SET token=nextval('queue_document_attempt_tokens') WHERE organization='coalesced' AND document_id='v07'`); err != nil {
		t.Fatal(err)
	}
	counter.n.Store(0)
	attempts.renewOnce()
	if n := counter.n.Load(); n != 1 {
		t.Fatalf("renewing %d held leases took %d statements, want 1", workers, n)
	}
	if attempts.holds(held["v07"]) || len(attempts.tracked) != workers-1 {
		t.Fatalf("after renewal, taken-over attempt held = %v and %d attempts held; want it dropped and %d held", attempts.holds(held["v07"]), len(attempts.tracked), workers-1)
	}
	var stale int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM queue_document_attempts WHERE organization='coalesced' AND document_id<>'v07' AND lease_until<=$1`, latest).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("%d held leases were not extended past every claim (err %v)", stale, err)
	}
	close(finish)
	for range workers {
		if err := <-done; err != nil {
			t.Fatalf("tracked work = %v, want its own nil result", err)
		}
	}
	var left []string
	if err := pool.QueryRow(ctx, `SELECT coalesce(array_agg(document_id),'{}') FROM queue_document_attempts WHERE organization='coalesced'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, []string{"v07"}) {
		t.Fatalf("rows left after release = %v, want only the taken-over v07", left)
	}
}
