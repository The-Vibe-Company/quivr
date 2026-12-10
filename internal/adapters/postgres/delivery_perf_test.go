package postgres_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
)

const deliveryPerfWindow = time.Hour

var deliveryPerfRetryable = monitoring.AttemptOutcome{Outcome: monitoring.AttemptRetryableError, HTTPStatus: 503, ErrorCode: "webhook_http_status", ErrorMessage: "receiver returned HTTP 503"}

// deliveryPerfTracedStore is a DeliveryStore over a one-connection pool whose
// exchanges are traced: a batch left undrained on any path breaks the next call.
func deliveryPerfTracedStore(tb testing.TB, ctx context.Context, f *deliveryFixture) (postgres.DeliveryStore, *deliveryExchangeTracer) {
	tb.Helper()
	tracer := &deliveryExchangeTracer{}
	cfg := f.pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(traced.Close)
	return postgres.DeliveryStore{Pool: traced, Organization: f.org}, tracer
}

// deliveryPerfExchange returns the one exchange containing marker.
func deliveryPerfExchange(t *testing.T, exchanges [][]string, marker string) []string {
	t.Helper()
	var found []string
	for _, e := range exchanges {
		for _, statement := range e {
			if strings.Contains(statement, marker) {
				if found != nil {
					t.Fatalf("several exchanges contain %q: %q", marker, exchanges)
				}
				found = e
				break
			}
		}
	}
	if found == nil {
		t.Fatalf("no exchange contains %q: %q", marker, exchanges)
	}
	return found
}

// deliveryPerfRequireOrder requires markers in statement order within one batch.
func deliveryPerfRequireOrder(t *testing.T, batch []string, markers ...string) {
	t.Helper()
	at := 0
	for _, marker := range markers {
		for at < len(batch) && !strings.Contains(batch[at], marker) {
			at++
		}
		if at == len(batch) {
			t.Fatalf("batch lost statement order at %q: %q", marker, batch)
		}
		at++
	}
}

// deliveryPerfAtMost bounds the exchanges of one call (transaction control excluded).
func deliveryPerfAtMost(t *testing.T, name string, exchanges [][]string, limit int) {
	t.Helper()
	if len(exchanges) > limit {
		t.Fatalf("%s exchanges=%d, want at most %d: %q", name, len(exchanges), limit, exchanges)
	}
}

// Owns the per-item Admit and Record round-trip contract: each path sends its
// fences, locks and guarded reads as one batch in the established lock order,
// then its writes as one batch (the unknown-outcome recovery adds only its
// conditional insert), with every refusal, recovery, stale and replay outcome
// unchanged and the single pooled connection drained on every path.
func TestDeliveryPerfSingleDeliveryPipelines(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f := newDeliveryFixture(t, ctx, adapterPool(t, ctx), "adapter-delivery-perf-", 4)
	f.leaseAll()
	ds, tracer := deliveryPerfTracedStore(t, ctx, f)
	org := f.org
	retry := monitoring.Retry{Delay: 30 * time.Second, Window: deliveryPerfWindow}
	attemptOutcomes := func(attemptID string) int {
		return f.count(`SELECT count(*) FROM delivery_attempt_outcomes WHERE organization=$1 AND attempt_id=$2`, org, attemptID)
	}

	// Refusal: the group guard declines, then one read batch and one write batch.
	d0 := f.deliveries[0]
	w := f.claimOne(d0)
	tracer.take()
	if _, refused, err := ds.Admit(ctx, w, deliveryPerfWindow, func(string, string) bool { return false }); err != nil || refused != "destination_unavailable" {
		t.Fatalf("refusal=%q %v", refused, err)
	}
	exchanges := tracer.take()
	deliveryPerfAtMost(t, "refused admission", exchanges, 3)
	deliveryPerfRequireOrder(t, deliveryPerfExchange(t, exchanges, "lease_until=$3 AND lease_until>now()"),
		"organization_journals", "journal_request_claims", "FROM records r", "FROM subscriptions s", "e.resource_type='record'", "lease_until=$3 AND lease_until>now()", "FOR UPDATE OF d")
	if f.attempts(d0) != 0 || !f.parked(d0) || f.read(d0).State != "pending" || f.updates(d0) != 0 {
		t.Fatal("refusal must park without an attempt")
	}

	// A retryable outcome: one lock/append batch, then one write batch.
	first, refused, err := ds.Admit(ctx, f.claimOne(d0), deliveryPerfWindow, f.configured)
	if err != nil || refused != "" || first.Number != 1 {
		t.Fatalf("first admission=%+v %q %v", first, refused, err)
	}
	tracer.take()
	if err = ds.Record(ctx, first, deliveryPerfRetryable, retry); err != nil {
		t.Fatal(err)
	}
	exchanges = tracer.take()
	deliveryPerfAtMost(t, "retryable record", exchanges, 2)
	deliveryPerfRequireOrder(t, exchanges[0], "organization_journals", "FROM delivery_outbox WHERE organization=$1 AND delivery_id=$2 FOR UPDATE",
		"FROM deliveries WHERE organization=$1 AND id=$2 FOR UPDATE", "INSERT INTO delivery_attempt_outcomes")
	notice := f.read(d0)
	if at, ok := f.outbox(d0); notice.State != "pending" || notice.LastOutcome != monitoring.AttemptRetryableError || f.updates(d0) != 2 || !ok || f.parked(d0) ||
		notice.NextAttemptAt == nil || !notice.NextAttemptAt.Equal(at) || at.Before(time.Now().Add(20*time.Second)) {
		t.Fatalf("retryable record %+v", notice)
	}
	// Replay never overwrites the outcome, commits nothing and stays one batch.
	tracer.take()
	if err = ds.Record(ctx, first, monitoring.AttemptOutcome{Outcome: monitoring.AttemptPermanentError}, retry); err != nil {
		t.Fatal(err)
	}
	deliveryPerfAtMost(t, "replayed record", tracer.take(), 1)
	if notice = f.read(d0); notice.State != "pending" || notice.LastOutcome != monitoring.AttemptRetryableError || f.updates(d0) != 2 || attemptOutcomes(first.AttemptID) != 1 {
		t.Fatalf("replayed record changed the Delivery %+v", notice)
	}

	// A retry admission: the group guard declines, then the per-item batches.
	w = f.claimOne(d0)
	tracer.take()
	second, refused, err := ds.Admit(ctx, w, deliveryPerfWindow, f.configured)
	if err != nil || refused != "" || second.Number != 2 || second.AttemptID == first.AttemptID || second.EventID != first.EventID || string(second.Body) != string(first.Body) {
		t.Fatalf("retry admission=%+v %q %v", second, refused, err)
	}
	deliveryPerfAtMost(t, "retry admission", tracer.take(), 3)
	if notice = f.read(d0); notice.State != "delivering" || notice.AttemptCount != 2 || f.attempts(d0) != 2 || f.updates(d0) != 3 {
		t.Fatalf("retry admission %+v", notice)
	}

	// A stale outcome is appended and committed without moving the Delivery.
	if _, err = f.pool.Exec(ctx, `UPDATE deliveries SET state='pending' WHERE organization=$1 AND id=$2`, org, d0); err != nil {
		t.Fatal(err)
	}
	tracer.take()
	if err = ds.Record(ctx, second, deliveryPerfRetryable, retry); err != nil {
		t.Fatal(err)
	}
	deliveryPerfAtMost(t, "stale record", tracer.take(), 1)
	if notice = f.read(d0); notice.State != "pending" || f.updates(d0) != 3 || attemptOutcomes(second.AttemptID) != 1 {
		t.Fatalf("stale record moved the Delivery %+v", notice)
	}

	// A lost lease: the read batch alone, and the connection stays usable.
	d1 := f.deliveries[1]
	stale := f.claimOne(d1)
	current := f.claimOne(d1)
	tracer.take()
	if _, refused, err = ds.Admit(ctx, stale, deliveryPerfWindow, f.configured); err != nil || refused != "lease_lost" {
		t.Fatalf("stale lease=%q %v", refused, err)
	}
	deliveryPerfAtMost(t, "lost lease", tracer.take(), 2)
	if f.attempts(d1) != 0 {
		t.Fatal("lost lease admitted")
	}
	lost, refused, err := ds.Admit(ctx, current, deliveryPerfWindow, f.configured)
	if err != nil || refused != "" || lost.Number != 1 {
		t.Fatalf("current lease=%+v %q %v", lost, refused, err)
	}

	// Unknown-outcome recovery adds only its conditional insert.
	w = f.claimOne(d1)
	tracer.take()
	recovered, refused, err := ds.Admit(ctx, w, deliveryPerfWindow, f.configured)
	if err != nil || refused != "" || recovered.Number != 2 {
		t.Fatalf("recovery=%+v %q %v", recovered, refused, err)
	}
	deliveryPerfAtMost(t, "recovery admission", tracer.take(), 4)
	var outcome string
	if err = f.pool.QueryRow(ctx, `SELECT outcome FROM delivery_attempt_outcomes WHERE organization=$1 AND attempt_id=$2`, org, lost.AttemptID).Scan(&outcome); err != nil || outcome != "unknown" {
		t.Fatalf("lost attempt outcome=%q %v", outcome, err)
	}
	// pending (recovery) and delivering (attempt 2) follow the first delivering.
	if notice = f.read(d1); notice.State != "delivering" || notice.AttemptCount != 2 || f.updates(d1) != 3 {
		t.Fatalf("recovery %+v updates=%d", notice, f.updates(d1))
	}

	// Window elapsed: exhausted without an attempt in one write batch.
	d2 := f.deliveries[2]
	f.age(d2, 2*deliveryPerfWindow)
	w = f.claimOne(d2)
	tracer.take()
	if _, refused, err = ds.Admit(ctx, w, deliveryPerfWindow, f.configured); err != nil || refused != "window_elapsed" {
		t.Fatalf("elapsed=%q %v", refused, err)
	}
	deliveryPerfAtMost(t, "elapsed admission", tracer.take(), 3)
	if _, ok := f.outbox(d2); ok || f.read(d2).State != "exhausted" || f.exhaustedReason(d2) != "window_elapsed" || f.attempts(d2) != 0 || f.updates(d2) != 1 {
		t.Fatal("elapsed admission must exhaust without an attempt")
	}

	// Terminal work left in the outbox is removed without an event.
	d3 := f.deliveries[3]
	if _, err = f.pool.Exec(ctx, `UPDATE deliveries SET state='delivered' WHERE organization=$1 AND id=$2`, org, d3); err != nil {
		t.Fatal(err)
	}
	w = f.claimOne(d3)
	tracer.take()
	if _, refused, err = ds.Admit(ctx, w, deliveryPerfWindow, f.configured); err != nil || refused != "terminal" {
		t.Fatalf("terminal=%q %v", refused, err)
	}
	deliveryPerfAtMost(t, "terminal admission", tracer.take(), 3)
	if _, ok := f.outbox(d3); ok || f.updates(d3) != 0 || f.attempts(d3) != 0 {
		t.Fatal("terminal admission must only remove work")
	}

	// The recovered attempt is still acknowledged normally: delivered, work removed.
	tracer.take()
	if err = ds.Record(ctx, recovered, monitoring.AttemptOutcome{Outcome: monitoring.AttemptAcknowledged, HTTPStatus: 204}, monitoring.Retry{Window: deliveryPerfWindow}); err != nil {
		t.Fatal(err)
	}
	if notice = f.read(d1); notice.State != "delivered" || notice.LastOutcome != monitoring.AttemptAcknowledged || f.updates(d1) != 4 {
		t.Fatalf("acknowledged %+v", notice)
	}
	if _, ok := f.outbox(d1); ok {
		t.Fatal("acknowledged work kept")
	}
	if id := content.StableID("attempt", org, d1, "2"); recovered.AttemptID != id {
		t.Fatalf("attempt identity=%q want %q", recovered.AttemptID, id)
	}
}

// BenchmarkDeliveryPerfSingleDelivery measures the per-item paths a worker
// takes after the first attempt: a retry admission with its retryable outcome,
// and a refused admission. exchanges/op counts client/server round trips
// inside the transactions (BEGIN/COMMIT excluded).
func BenchmarkDeliveryPerfSingleDelivery(b *testing.B) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	f := newDeliveryFixture(b, ctx, adapterPool(b, ctx), "adapter-delivery-perf-bench-", 2)
	f.leaseAll()
	ds, tracer := deliveryPerfTracedStore(b, ctx, f)
	// A delay keeps the retried Delivery from being claimed by the other step.
	retry := monitoring.Retry{Delay: deliveryPerfWindow, Window: deliveryPerfWindow}

	// Past the first attempt, every admission takes the per-item path.
	if a, _ := f.admit(f.deliveries[0], deliveryPerfWindow, f.configured); a.Number != 1 {
		b.Fatal("first admission", a)
	} else if err := ds.Record(ctx, a, deliveryPerfRetryable, retry); err != nil {
		b.Fatal(err)
	}

	b.Run("admit_retry_record", func(b *testing.B) {
		d := f.deliveries[0]
		exchanges := 0
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			w := f.claimOne(d)
			tracer.take()
			b.StartTimer()
			a, refused, err := ds.Admit(ctx, w, deliveryPerfWindow, f.configured)
			if err != nil || refused != "" {
				b.Fatal(refused, err)
			}
			if err = ds.Record(ctx, a, deliveryPerfRetryable, retry); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			exchanges += len(tracer.take())
			b.StartTimer()
		}
		b.ReportMetric(float64(exchanges)/float64(b.N), "exchanges/op")
	})

	b.Run("admit_refused", func(b *testing.B) {
		d := f.deliveries[1]
		unconfigured := func(string, string) bool { return false }
		exchanges := 0
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			w := f.claimOne(d)
			tracer.take()
			b.StartTimer()
			if _, refused, err := ds.Admit(ctx, w, deliveryPerfWindow, unconfigured); err != nil || refused != "destination_unavailable" {
				b.Fatal(refused, err)
			}
			b.StopTimer()
			exchanges += len(tracer.take())
			b.StartTimer()
		}
		b.ReportMetric(float64(exchanges)/float64(b.N), "exchanges/op")
	})
}
