package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/registry"
)

// Owns batched queuePendingServingProjections and queueServingProjections:
// constant O(1) PG round trips on 256 pending versions, unchanged-format skip,
// idempotent replay, empty-slice no-op, and supersededID ErrGenerationChanged.
func TestQueuePendingServingProjectionsBatch256(t *testing.T) {
	if IsolatedAdapterDatabases() {
		t.Parallel()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	f := seedRoutingBatchFixture(t, ctx, routingBatch)

	// Mark all 256 versions pending. Keep 32 eligible records (i%8==3) on
	// application/pdf whose owner stays on pluginA so only text/plain changes.
	if _, err := f.pool.Exec(ctx, `UPDATE record_versions SET baseline_ready=false WHERE organization=$1`, f.org); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE accepted_revisions SET source_media_type='application/pdf'
		FROM generate_series(1, $2::int) i WHERE organization=$1 AND record_id='rec-'||lpad(i::text,4,'0') AND i % 8 = 3`, f.org, routingBatch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO pipeline_plan_roles(plan_id,role,registration_id) VALUES
		($1,'ingestion-route:application/pdf',$3),($2,'ingestion-route:application/pdf',$3)
		ON CONFLICT DO NOTHING`, f.planA, f.planB, f.regA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE active_pipeline_plan SET plan_id=$1`, f.planB); err != nil {
		t.Fatal(err)
	}
	spacesB, _ := json.Marshal([]content.GenerationSpace{
		{ID: f.spaceB, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: f.pluginB},
		{ID: f.spaceA, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: f.pluginA},
	})
	routeB, _ := json.Marshal(content.IngestionRouting{
		Default: f.pluginB,
		Routes:  map[string]string{"application/pdf": f.pluginA},
	})
	if _, err := f.pool.Exec(ctx, `UPDATE projection_generations SET space_id=$2,spaces=$3,ingestion_routing=$4 WHERE id=$1`, f.genID, f.spaceB, spacesB, routeB); err != nil {
		t.Fatal(err)
	}

	// Build PinSet with both pluginB (default) and pluginA (application/pdf route).
	pinA, err := f.regA.Pin()
	if err != nil {
		t.Fatal(err)
	}
	pinB, err := f.regB.Pin()
	if err != nil {
		t.Fatal(err)
	}
	nextSet, err := plugins.NewPinSet([]*plugins.Pin{pinA, pinB})
	if err != nil {
		t.Fatal(err)
	}
	if err = nextSet.ConfigureIngestion(plugins.IngestionRouting{
		Default: f.pluginB,
		Routes:  map[string]string{"application/pdf": f.pluginA},
	}); err != nil {
		t.Fatal(err)
	}

	tx, err := f.traced.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)

	// Empty slice must execute 0 queries.
	f.tracer.reset()
	if err = queueServingProjections(ctx, tx, nil); err != nil {
		t.Fatal(err)
	}
	if emptyStats := f.tracer.take(); emptyStats.wireRTTs != 0 {
		t.Fatalf("empty queueServingProjections executed %d RTTs, want 0", emptyStats.wireRTTs)
	}

	// Measure queuePendingServingProjections on 256 pending versions.
	f.tracer.reset()
	start := time.Now()
	if err = queuePendingServingProjections(ctx, tx, registry.Plan{ID: f.planA}, registry.Activation{Set: nextSet}); err != nil {
		t.Fatal(err)
	}
	dur := time.Since(start)
	stats := f.tracer.take()
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// 256 total - 16 withdrawn (i%16==0) - 32 unchanged pdf (i%8==3, disjoint from %16==0) = 208.
	var queued, pinned int
	if err = f.pool.QueryRow(ctx, `SELECT count(*) FROM serving_projections WHERE organization=$1`, f.org).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if err = f.pool.QueryRow(ctx, `SELECT count(*) FROM pipeline_plan_work WHERE kind='serving_projection' AND organization=$1`, f.org).Scan(&pinned); err != nil {
		t.Fatal(err)
	}
	t.Logf("QUEUE_PENDING 256 versions (208 eligible changed): wireRTTs=%d sqlRTTs=%d batchRTTs=%d batchQueries=%d dur=%v queued=%d pinned=%d",
		stats.wireRTTs, stats.sqlRTTs, stats.batchRTTs, stats.batchQueries, dur, queued, pinned)
	if queued != 208 || pinned != 208 {
		t.Fatalf("queued=%d pinned=%d, want 208/208", queued, pinned)
	}
	if stats.sqlRTTs > 6 || stats.batchRTTs > 1 {
		t.Fatalf("queuePendingServingProjections used sqlRTTs=%d batchRTTs=%d, want sqlRTTs<=6 batchRTTs<=1", stats.sqlRTTs, stats.batchRTTs)
	}

	// Idempotent replay inserts 0 rows and skips observeQueueRecords.
	tx2, err := f.traced.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback(ctx)
	f.tracer.reset()
	if err = queuePendingServingProjections(ctx, tx2, registry.Plan{ID: f.planA}, registry.Activation{Set: nextSet}); err != nil {
		t.Fatal(err)
	}
	if replayStats := f.tracer.take(); replayStats.batchRTTs != 0 {
		t.Fatalf("idempotent queuePendingServingProjections ran %d observation batches, want 0", replayStats.batchRTTs)
	}

	// Verify supersededID error contract on single-item queueServingProjection.
	var existingID string
	if err = tx2.QueryRow(ctx, `SELECT id FROM serving_projections WHERE organization=$1 AND version_id='ver-0001'`, f.org).Scan(&existingID); err != nil {
		t.Fatal(err)
	}
	if err = queueServingProjection(ctx, tx2, f.org, "ver-0001", existingID); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("queueServingProjection with matching supersededID = %v, want ErrGenerationChanged", err)
	}
}
