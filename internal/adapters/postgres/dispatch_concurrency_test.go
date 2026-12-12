package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/postgres"
)

// A concurrent indexing commit can replace a queue row between choosing the
// subscriptions and observing their new intents. Neither a whole event nor a
// page should lose that dispatch turn to an obsolete queue snapshot.
func TestEvaluationDispatchObservesConcurrentIndexing(t *testing.T) {
	parallelAdapterTest(t)
	for _, page := range []int{1, 32} {
		t.Run(fmt.Sprintf("page=%d", page), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			pool := adapterPool(t, ctx)
			f := newCorrectionFixture(t, ctx, pool, "adapter-observe-dispatch-")
			first, second := f.subscribe("one"), f.subscribe("two")
			record, version := f.publish("article", "first", "Neutral dispatch example")

			// Replace the tuple without changing its final value, as when two
			// changes on the same queue cancel out before commit.
			writer, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback(context.Background())
			tag, err := writer.Exec(ctx, `UPDATE queue_enrichment_records SET pending=pending
 WHERE organization=$1 AND record_id=$2`, f.org, record)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("hold queue row: %d rows, %v", tag.RowsAffected(), err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := (postgres.EvaluationStore{Pool: pool, Page: page}).FanOut(ctx)
				done <- err
			}()
			postgres.CheckQueueWriterMode(t, ctx, pool, writer, done)
			if err := writer.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var total, a, b int
			if err := pool.QueryRow(ctx, `SELECT count(*),
 count(*) FILTER (WHERE subscription_id=$3),count(*) FILTER (WHERE subscription_id=$4)
 FROM evaluation_intents WHERE organization=$1 AND record_version_id=$2`, f.org, version, first.ID, second.ID).Scan(&total, &a, &b); err != nil || total != 2 || a != 1 || b != 1 {
				t.Fatalf("dispatched %d intents (%d,%d), want one per subscription: %v", total, a, b, err)
			}
		})
	}
}
