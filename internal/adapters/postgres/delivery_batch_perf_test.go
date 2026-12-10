package postgres_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
)

// deliveryExchangeTracer records every client/server exchange: a standalone
// statement or one pipelined batch with its statements in queue order.
type deliveryExchangeTracer struct {
	mu        sync.Mutex
	exchanges [][]string
}

func (tr *deliveryExchangeTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.exchanges = append(tr.exchanges, []string{d.SQL})
	return ctx
}

func (*deliveryExchangeTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *deliveryExchangeTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	statements := make([]string, 0, d.Batch.Len())
	for _, q := range d.Batch.QueuedQueries {
		statements = append(statements, q.SQL)
	}
	tr.exchanges = append(tr.exchanges, statements)
	return ctx
}

func (*deliveryExchangeTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}
func (*deliveryExchangeTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData)     {}

// take returns the exchanges since the last call, without transaction control.
func (tr *deliveryExchangeTracer) take() [][]string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out [][]string
	for _, e := range tr.exchanges {
		if len(e) == 1 {
			switch strings.ToLower(strings.TrimSpace(e[0])) {
			case "begin", "commit", "rollback":
				continue
			}
		}
		out = append(out, e)
	}
	tr.exchanges = nil
	return out
}

// Owns the grouped admission read contract: the published-deliveries proof is
// pipelined as the last statement of the guard batch (after the journal fence,
// Record/Subscription locks and outbox/delivery locks), an unpublished
// boundary still returns ErrJournalUnpublished, and the batch is drained on
// that path so the only pooled connection stays usable.
func TestDeliveryGroupAdmissionPipelinesPublicationProof(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newCorrectionFixture(t, ctx, adapterPool(t, ctx), "adapter-delivery-pipeline-")
	sub := f.subscribe("first")
	journal := postgres.JournalStore{Pool: f.pool}
	if err := journal.SetParallel(ctx, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := journal.SetParallel(context.Background(), false); err != nil {
			t.Error(err)
		}
	})
	advance := func() {
		t.Helper()
		for range 2 {
			if _, err := journal.Advance(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	record, version := f.publish("article", "first-version", "A neutral article")
	advance()
	evaluation := postgres.EvaluationStore{Pool: f.pool, Page: 1}
	if _, err := evaluation.FanOut(ctx); err != nil {
		t.Fatal(err)
	}
	in := f.intent(sub, record, version)
	if err := f.pool.QueryRow(ctx, `SELECT sequence FROM evaluation_intents WHERE organization=$1 AND subscription_version_id=$2 AND record_version_id=$3`, f.org, sub.Current.VersionID, version).Scan(&in.Sequence); err != nil {
		t.Fatal(err)
	}
	if outcome, err := evaluation.CommitMatch(ctx, in, f.evidence(sub)); err != nil || outcome != monitoring.OutcomeMatched {
		t.Fatalf("match=%s %v", outcome, err)
	}

	// One connection: an undrained batch would break every following call.
	tracer := &deliveryExchangeTracer{}
	cfg := f.pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	ds := postgres.DeliveryStore{Pool: traced, Organization: f.org}
	works, err := ds.ClaimDeliveries(ctx, time.Minute, 1)
	if err != nil || len(works) != 1 {
		t.Fatalf("delivery claim=%+v %v", works, err)
	}
	configured := func(string, string) bool { return true }

	tracer.take()
	_, _, errs := ds.AdmitDeliveries(ctx, works, time.Hour, configured)
	if !errors.Is(errs[0], postgres.ErrJournalUnpublished) {
		t.Fatalf("unpublished notice admitted by group: %v", errs[0])
	}
	// Formerly the guard batch plus a separate publication query (2 RTTs).
	exchanges := tracer.take()
	if len(exchanges) != 1 {
		t.Fatalf("unpublished group admission exchanges=%d, want 1 batch: %q", len(exchanges), exchanges)
	}
	batch := exchanges[0]
	markers := []string{"organization_journals", "journal_request_claims", "FROM records r", "FROM subscriptions s", "locked_deliveries", "e.resource_type='record'"}
	at := 0
	for _, marker := range markers {
		for at < len(batch) && !strings.Contains(batch[at], marker) {
			at++
		}
		if at == len(batch) {
			t.Fatalf("guard batch lost lock order at %q: %q", marker, batch)
		}
	}
	if at != len(batch)-1 || !strings.Contains(batch[len(batch)-2], "locked_deliveries") {
		t.Fatalf("publication proof must follow the admission read last: %q", batch)
	}
	// The per-item path keeps its own proof and agrees on the same boundary.
	if _, _, err = ds.Admit(ctx, works[0], time.Hour, configured); !errors.Is(err, postgres.ErrJournalUnpublished) {
		t.Fatalf("unpublished notice admitted per item: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM delivery_attempts WHERE organization=$1`, f.org); n != 0 {
		t.Fatalf("unpublished admission wrote attempts=%d", n)
	}

	advance()
	tracer.take()
	attempts, refused, errs := ds.AdmitDeliveries(ctx, works, time.Hour, configured)
	if errs[0] != nil || refused[0] != "" || attempts[0].Number != 1 || attempts[0].DeliveryID != works[0].DeliveryID {
		t.Fatalf("published group admission=%+v refused=%q %v", attempts[0], refused[0], errs[0])
	}
	// Guard batch, then the write batch: no standalone publication query.
	if exchanges = tracer.take(); len(exchanges) != 2 || !strings.Contains(exchanges[0][len(exchanges[0])-1], "e.resource_type='record'") {
		t.Fatalf("published group admission exchanges=%q, want guard and write batches", exchanges)
	}
}
