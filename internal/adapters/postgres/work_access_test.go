package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A worker can cache a generic plan while its Organization has just one
// batch. Keep the growth uncommitted so auto-analyze cannot race the probe.
func TestIngestionPointWorkBeforeAnalyze(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := indexedAdapterPool(t, ctx)
	seedQueueCorpus(t, ctx, pool, "example")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`SET LOCAL plan_cache_mode = force_generic_plan;
INSERT INTO projection_generations(id,collection,profile_version,active) VALUES('generation','fixture','1',true)`)
	seed := func(start, end int) {
		t.Helper()
		exec(`WITH batch AS (
 INSERT INTO records(organization,id,corpus_id,namespace,record_key,desired_version_id)
 SELECT 'example','record-'||md5(i::text),'corpus','feed',i::text,'v-'||i FROM generate_series($1::int,$2::int) i
 RETURNING *
), revisions AS (
 INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command,accepted_at)
 SELECT organization,id,'text',md5(id),desired_version_id,1,'1','{}',now() FROM batch
)
 INSERT INTO ingestion_receipts(organization,id,request_key,canonical_request,command,corpus_id,record_id,acceptance_order,slot,digest)
 SELECT organization,'receipt-'||record_key,record_key,'','{}',corpus_id,id,1,'text',md5(id) FROM batch`, start, end)
	}
	const receiptArgs = "('example','receipt-%d')"
	queries := []struct{ name, sql, params string }{
		{"work", receiptWorkSQL, receiptArgs},
		{"stage1", loadStage1SQL, receiptArgs},
		{"publication", publicationWorkSQL, receiptArgs},
		{"metadata", projectionMetadataOneSQL, "('example',ARRAY['v-%d'],'generation',ARRAY['{}'])"},
	}
	seed(1, 25)
	for _, q := range queries {
		exec("PREPARE " + q.name + " AS " + q.sql)
		exec("EXECUTE " + q.name + fmt.Sprintf(q.params, 1))
	}
	seed(26, 256)
	for _, q := range queries {
		run := "EXECUTE " + q.name + fmt.Sprintf(q.params, 256)
		var plan []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON) "+run).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		blocks := queueWorkBlocks(t, plan)
		t.Logf("%s touched %d shared buffers", q.name, blocks)
		// Leave room for index depth and trigger writes, but not a lookup
		// for each of the 256 candidates.
		if blocks > 128 {
			t.Errorf("%s touched %d shared buffers for one receipt, want at most 128", q.name, blocks)
		}
		if q.name == "metadata" {
			run = "SELECT 1 FROM projection_metadata WHERE organization='example' AND version_id='v-256' AND generation_id='generation'"
		}
		if tag, err := tx.Exec(ctx, run); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("%s must reach the last Version, got %v, %v", q.name, tag, err)
		}
	}
}
