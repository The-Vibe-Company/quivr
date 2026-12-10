package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A withdrawal sends its fences, guarded lookup and Record fence advance in
// one exchange and its Tombstone, Receipt and Record event in a second, and
// keeps the replay, conflict, missing-Corpus and once-per-identity rules.
func TestWithdrawPipelinesFencesAndFacts(t *testing.T) {
	parallelAdapterTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	trace := &spaceExchanges{}
	cfg := postgres.AdapterPoolConfig(t, ctx)
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	org := fmt.Sprintf("adapter-withdraw-batches-%d", time.Now().UnixNano())
	scope := corpus.Scope{Organization: org}
	c, _, err := (postgres.Store{Pool: pool}).Create(ctx, org, corpus.CreateInput{Key: "withdraw", Name: "Withdraw"})
	if err != nil {
		t.Fatal(err)
	}
	store := postgres.SubmissionStore{Pool: pool}
	counted := context.WithValue(ctx, countExchanges{}, true)
	withdraw := func(w content.Withdrawal) (content.Receipt, int64, error) {
		t.Helper()
		trace.n.Store(0)
		receipt, err := store.Withdraw(counted, scope, w)
		return receipt, trace.n.Load(), err
	}
	facts := func(recordID string) (events, tombstones, receipts int, order int64, withdrawn bool) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM change_events WHERE organization=$1 AND event_type='record.withdrawn' AND resource_id=$2),
 (SELECT count(*) FROM tombstones WHERE organization=$1 AND record_id=$2),
 (SELECT count(*) FROM ingestion_receipts WHERE organization=$1 AND route_family='withdrawal' AND record_id=$2),
 coalesce((SELECT acceptance_order FROM records WHERE organization=$1 AND id=$2),-1),
 coalesce((SELECT withdrawn FROM records WHERE organization=$1 AND id=$2),false)`, org, recordID).Scan(&events, &tombstones, &receipts, &order, &withdrawn); err != nil {
			t.Fatal(err)
		}
		return
	}

	// First-seen identity: BEGIN, fence batch, facts batch, COMMIT.
	source := content.Source{CorpusID: c.ID, Namespace: "withdraw", RecordKey: "first-seen"}
	first := content.Withdrawal{Key: "wd-1", Source: source}
	resolved, trips, err := withdraw(first)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.State != "resolved" || resolved.Outcome != "withdrawal_applied" || resolved.RecordID == "" {
		t.Fatalf("unexpected withdrawal Receipt: %+v", resolved)
	}
	if trips != 4 {
		t.Fatalf("withdrawal took %d exchanges, want 4", trips)
	}
	if events, tombstones, receipts, order, withdrawn := facts(resolved.RecordID); events != 1 || tombstones != 1 || receipts != 1 || order != 1 || !withdrawn {
		t.Fatalf("first withdrawal facts: events=%d tombstones=%d receipts=%d order=%d withdrawn=%v", events, tombstones, receipts, order, withdrawn)
	}

	// Replay returns the stored Receipt without advancing the fence.
	replay, trips, err := withdraw(first)
	if err != nil || replay.ID != resolved.ID || replay.Outcome != "withdrawal_applied" {
		t.Fatalf("withdrawal replay diverged: %+v %v", replay, err)
	}
	if trips > 4 {
		t.Fatalf("withdrawal replay took %d exchanges, want at most 4", trips)
	}
	changed := first
	changed.Reason = "different reason"
	if _, _, err = withdraw(changed); !errors.Is(err, content.ErrConflict) {
		t.Fatalf("changed withdrawal under the same key did not conflict: %v", err)
	}
	if events, tombstones, receipts, order, _ := facts(resolved.RecordID); events != 1 || tombstones != 1 || receipts != 1 || order != 1 {
		t.Fatalf("replay or conflict wrote facts: events=%d tombstones=%d receipts=%d order=%d", events, tombstones, receipts, order)
	}

	// A new key on a withdrawn identity stores a Receipt and advances the
	// fence, but neither a second Tombstone nor a second Record event.
	again, trips, err := withdraw(content.Withdrawal{Key: "wd-2", Source: source})
	if err != nil || again.ID == resolved.ID || again.RecordID != resolved.RecordID {
		t.Fatalf("repeat withdrawal with a new key: %+v %v", again, err)
	}
	if trips != 4 {
		t.Fatalf("repeat withdrawal took %d exchanges, want 4", trips)
	}
	if events, tombstones, receipts, order, _ := facts(resolved.RecordID); events != 1 || tombstones != 1 || receipts != 2 || order != 2 {
		t.Fatalf("repeat withdrawal facts: events=%d tombstones=%d receipts=%d order=%d", events, tombstones, receipts, order)
	}

	// An accepted Record withdraws with its acceptance order advanced past the submission.
	accepted := content.Source{CorpusID: c.ID, Namespace: "withdraw", RecordKey: "accepted"}
	receipt, err := store.Accept(ctx, scope, content.Command{Key: "accept", Source: accepted, Content: content.Text{Kind: "text", Text: "withdraw after acceptance"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, trips, err = withdraw(content.Withdrawal{Key: "wd-accepted", Source: accepted}); err != nil || trips != 4 {
		t.Fatalf("withdrawing an accepted Record: %d exchanges, %v", trips, err)
	}
	if events, tombstones, receipts, order, withdrawn := facts(receipt.RecordID); events != 1 || tombstones != 1 || receipts != 1 || order != 2 || !withdrawn {
		t.Fatalf("accepted withdrawal facts: events=%d tombstones=%d receipts=%d order=%d withdrawn=%v", events, tombstones, receipts, order, withdrawn)
	}

	// A missing Corpus refuses without creating a Record identity.
	missing := content.Withdrawal{Key: "wd-missing", Source: content.Source{CorpusID: "missing-corpus", Namespace: "withdraw", RecordKey: "ghost"}}
	if _, _, err = withdraw(missing); !errors.Is(err, corpus.ErrNotFound) {
		t.Fatalf("withdrawal in a missing Corpus: %v", err)
	}
	var records int
	if err = pool.QueryRow(ctx, "SELECT count(*) FROM records WHERE organization=$1 AND corpus_id='missing-corpus'", org).Scan(&records); err != nil || records != 0 {
		t.Fatalf("missing Corpus created %d Records: %v", records, err)
	}

	// Concurrent withdrawals of one first-seen identity under different keys
	// serialize on its fences: every key resolves and one event is appended.
	racing := content.Source{CorpusID: c.ID, Namespace: "withdraw", RecordKey: "racing"}
	const writers = 4
	var wg sync.WaitGroup
	ids := make([]string, writers)
	errs := make([]error, writers)
	for i := range writers {
		wg.Go(func() {
			r, err := store.Withdraw(ctx, scope, content.Withdrawal{Key: fmt.Sprintf("race-%d", i), Source: racing})
			ids[i], errs[i] = r.RecordID, err
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("racing withdrawal %d: %v", i, err)
		}
	}
	if events, tombstones, receipts, order, withdrawn := facts(ids[0]); events != 1 || tombstones != 1 || receipts != writers || order != writers || !withdrawn {
		t.Fatalf("racing withdrawal facts: events=%d tombstones=%d receipts=%d order=%d withdrawn=%v", events, tombstones, receipts, order, withdrawn)
	}
}
