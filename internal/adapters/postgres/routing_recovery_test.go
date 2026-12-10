package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/routing"
)

// Owns batched recoverRouting: bounded candidate lookups and O(1) PG round
// trips on 256 records, queuing both current and distinct desired versions,
// skipping withdrawn records, inheriting receipt work queues, and idempotent replay.
func TestRoutingRecoveryBatch256AndIdempotency(t *testing.T) {
	if IsolatedAdapterDatabases() {
		t.Parallel()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	f := seedRoutingBatchFixture(t, ctx, routingBatch)

	// Give 10 eligible records (i=1..10) a distinct pending desired_version_id so
	// recoverRouting must admit BOTH current and desired versions in the same batch.
	if _, err := f.pool.Exec(ctx, `INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command,source_media_type)
		SELECT $1, 'rec-'||lpad(i::text,4,'0'), 's2', 'dig2-'||lpad(i::text,4,'0'), 'ver2-'||lpad(i::text,4,'0'), 1000+i, '', '{}', 'text/plain'
		FROM generate_series(1, 10) i`, f.org); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,baseline_ready,quarantined,processing)
		SELECT $1, 'ver2-'||lpad(i::text,4,'0'), 'rec-'||lpad(i::text,4,'0'), 's2', 'dig2-'||lpad(i::text,4,'0'), 1000+i, '', 'blob-text', 'blob-manifest', '{}', false, false, 'queued'
		FROM generate_series(1, 10) i`, f.org); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE records SET desired_version_id='ver2-'||lpad(i::text,4,'0')
		FROM generate_series(1, 10) i WHERE organization=$1 AND id='rec-'||lpad(i::text,4,'0')`, f.org); err != nil {
		t.Fatal(err)
	}

	// Switch active plan + generation routing to pluginB and seed gaps for eligible current versions.
	if _, err := f.pool.Exec(ctx, `UPDATE active_pipeline_plan SET plan_id=$1`, f.planB); err != nil {
		t.Fatal(err)
	}
	spacesB, _ := json.Marshal([]content.GenerationSpace{
		{ID: f.spaceB, Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: f.pluginB},
		{ID: f.spaceA, Metric: "cosine", Role: content.SpaceEvaluation, OwnerPluginID: f.pluginA},
	})
	routeB, _ := json.Marshal(content.IngestionRouting{Default: f.pluginB})
	if _, err := f.pool.Exec(ctx, `UPDATE projection_generations SET space_id=$2,spaces=$3,ingestion_routing=$4 WHERE id=$1`, f.genID, f.spaceB, spacesB, routeB); err != nil {
		t.Fatal(err)
	}
	epoch := "epoch-recovery-256"
	if _, err := f.pool.Exec(ctx, `INSERT INTO routing_switch_state(singleton,epoch) VALUES(true,$1) ON CONFLICT(singleton) DO UPDATE SET epoch=EXCLUDED.epoch`, epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO routing_coverage_gaps(epoch,organization,record_id,corpus_id,version_id,owner_plugin_id,space_id,missing_segments,fallback_owner,fallback_space,cutover_required)
		SELECT $1, $2, 'rec-'||lpad(i::text,4,'0'), $3, 'ver-'||lpad(i::text,4,'0'), $4, $5, 2, $6, $7, false
		FROM generate_series(1, $8::int) i WHERE i % 16 <> 0`,
		epoch, f.org, f.corpusID, f.pluginB, f.spaceB, f.pluginA, f.spaceA, routingBatch); err != nil {
		t.Fatal(err)
	}
	reqRaw, _ := json.Marshal(routing.Command{Kind: routing.KindRollback, Target: f.planB})
	setRaw, _ := json.Marshal(routingSettings{NoRoutingChange: false})
	if _, err := f.pool.Exec(ctx, `INSERT INTO routing_operations(organization,id,kind,request_key,request,state,phase,settings) VALUES($1,$2,'routing_rollback','rk-rec',$3,'succeeded','recovery',$4)`,
		f.org, epoch, reqRaw, setRaw); err != nil {
		t.Fatal(err)
	}

	store := RoutingStore{Pool: f.traced}
	f.tracer.reset()
	start := time.Now()
	if _, err := store.StepRouting(ctx, f.org, epoch); err != nil {
		t.Fatal(err)
	}
	dur := time.Since(start)
	stats := f.tracer.take()

	// 256 total - 16 withdrawn = 240 eligible current versions + 10 distinct desired versions = 250.
	var queued, pinned, bulkCount, liveCount int
	if err := f.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE work_queue='bulk'), count(*) FILTER (WHERE work_queue='live') FROM serving_projections WHERE organization=$1`, f.org).Scan(&queued, &bulkCount, &liveCount); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pipeline_plan_work WHERE kind='serving_projection' AND organization=$1`, f.org).Scan(&pinned); err != nil {
		t.Fatal(err)
	}
	t.Logf("RECOVER 256 records (250 versions): wireRTTs=%d sqlRTTs=%d batchRTTs=%d batchQueries=%d dur=%v queued=%d pinned=%d bulk=%d live=%d",
		stats.wireRTTs, stats.sqlRTTs, stats.batchRTTs, stats.batchQueries, dur, queued, pinned, bulkCount, liveCount)
	if queued != 250 || pinned != 250 {
		t.Fatalf("queued=%d pinned=%d, want 250/250", queued, pinned)
	}
	// Even i (128 total) minus i%16==0 (16 withdrawn) = 112 bulk current versions;
	// remaining 128 odd current + 10 desired (no receipt -> default 'live') = 138 live.
	if bulkCount != 112 || liveCount != 138 {
		t.Fatalf("work_queue split: bulk=%d live=%d, want 112/138", bulkCount, liveCount)
	}
	if stats.sqlRTTs > 8 || stats.batchRTTs > 1 {
		t.Fatalf("recoverRouting used sqlRTTs=%d batchRTTs=%d for 256 records, want sqlRTTs<=8 batchRTTs<=1", stats.sqlRTTs, stats.batchRTTs)
	}
	var candidates []rttEntry
	for _, entry := range stats.entries {
		if strings.Contains(entry.sql, "routing_coverage_gaps") && strings.Contains(entry.sql, "accepted_revisions") {
			candidates = append(candidates, entry)
		}
	}
	if len(candidates) != 1 {
		t.Fatalf("captured %d recovery candidate queries, want 1", len(candidates))
	}
	var plan []struct{ Plan recoveryPlanNode }
	if err := f.pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+candidates[0].sql, candidates[0].args...).Scan(&plan); err != nil {
		t.Fatalf("explain recovery candidates: %v", err)
	}
	if len(plan) != 1 {
		t.Fatalf("EXPLAIN returned %d plans, want 1", len(plan))
	}
	// Allow headroom over three key lookups per input, while catching scans
	// that repeatedly visit other rows in the same Organization.
	visits := plan[0].Plan.candidateLookupVisits()
	const maxVisits = 4 * (routingBatch + 10)
	if visits == 0 || visits > maxVisits {
		t.Fatalf("recovery candidate query visited %.0f rows, want 1..%d for %d input versions", visits, maxVisits, routingBatch+10)
	}
	t.Logf("recovery candidate lookups visited %.0f rows (limit %d)", visits, maxVisits)

	// Idempotent replay from cursor='' must insert 0 rows and skip observeQueueRecords.
	if _, err := f.pool.Exec(ctx, `UPDATE routing_operations SET phase='recovery',cursor_organization='',cursor_record='' WHERE id=$1`, epoch); err != nil {
		t.Fatal(err)
	}
	f.tracer.reset()
	if _, err := store.StepRouting(ctx, f.org, epoch); err != nil {
		t.Fatal(err)
	}
	replayStats := f.tracer.take()
	if replayStats.batchRTTs != 0 {
		t.Fatalf("idempotent recovery replay triggered %d observation batches, want 0", replayStats.batchRTTs)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM serving_projections WHERE organization=$1`, f.org).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 250 {
		t.Fatalf("serving_projections after idempotent replay = %d, want 250", queued)
	}
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pipeline_plan_work WHERE kind='serving_projection' AND organization=$1`, f.org).Scan(&pinned); err != nil {
		t.Fatal(err)
	}
	if pinned != 250 {
		t.Fatalf("serving projection pins after idempotent replay = %d, want 250", pinned)
	}

	// Next step sees empty trailing page and advances to cleanup.
	if _, err := store.StepRouting(ctx, f.org, epoch); err != nil {
		t.Fatal(err)
	}
	var phase string
	if err := f.pool.QueryRow(ctx, `SELECT phase FROM routing_operations WHERE id=$1`, epoch).Scan(&phase); err != nil {
		t.Fatal(err)
	}
	if phase != "cleanup" {
		t.Fatalf("phase after trailing empty recovery page = %q, want cleanup", phase)
	}
}

type recoveryPlanNode struct {
	Relation string             `json:"Relation Name"`
	Rows     float64            `json:"Actual Rows"`
	Filtered float64            `json:"Rows Removed by Filter"`
	Loops    float64            `json:"Actual Loops"`
	Plans    []recoveryPlanNode `json:"Plans"`
}

func (p recoveryPlanNode) candidateLookupVisits() float64 {
	var visits float64
	switch p.Relation {
	case "record_versions", "records", "accepted_revisions":
		visits = (p.Rows + p.Filtered) * p.Loops
	}
	for _, child := range p.Plans {
		visits += child.candidateLookupVisits()
	}
	return visits
}
