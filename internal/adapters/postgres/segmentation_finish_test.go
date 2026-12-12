package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// A publisher locks the Record before checking its Version. A segment
// writer waiting on that Record must leave the Version free for the check.
func TestSaveSegmentationLeavesVersionFreeWhileWaitingForRecord(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := segmentWritePool(t, ctx, 3, nil)
	const org, version = "segments", "version"
	seedSegmentWriteVersion(t, ctx, pool, org, "corpus", "record", version)
	if _, err := pool.Exec(ctx, `INSERT INTO change_journal_publication(singleton,parallel) VALUES(true,true)
 ON CONFLICT(singleton) DO UPDATE SET parallel=true`); err != nil {
		t.Fatal(err)
	}
	publisher, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Rollback(context.Background())
	var record string
	if err := publisher.QueryRow(ctx, `SELECT id FROM records WHERE organization=$1 AND id='record' FOR UPDATE`, org).Scan(&record); err != nil {
		t.Fatal(err)
	}
	observer, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Release()
	// Only the third connection is available to SaveSegmentation.
	var writerPID int32
	if err := pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&writerPID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- (ProjectionStore{Pool: pool}).SaveSegmentation(ctx, org, buildTestSegmentation(org, version, "recipe", 1))
	}()
	if err := waitForPostgresBlock(ctx, observer, writerPID, int32(publisher.Conn().PgConn().PID())); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := publisher.QueryRow(ctx, `SELECT id FROM record_versions
 WHERE organization=$1 AND record_id=$2 AND id=$3 FOR UPDATE NOWAIT`, org, record, version).Scan(&id); err != nil {
		t.Errorf("publisher cannot lock the version while segmentation waits for the record: %v", err)
	}
	if err := publisher.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Statements and round trips stay constant even if a lock joins every
// Record to every Version. Measure real work before the first ANALYZE.
func TestVersionPublicationLocksBoundWorkBeforeAnalyze(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := MigratedAdapterPool(t, ctx)
	seedSegmentWriteVersion(t, ctx, pool, "org", "corpus", "target", "version")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	// Keep the population uncommitted so auto-analyze cannot race the probe.
	if _, err := tx.Exec(ctx, `INSERT INTO change_journal_publication(singleton,parallel) VALUES(true,true)
 ON CONFLICT(singleton) DO UPDATE SET parallel=true;
INSERT INTO records(organization,id,corpus_id,namespace,record_key)
 SELECT 'org','r-'||md5(n::text),'corpus','docs','key-'||n FROM generate_series(1,256) n;
INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,text_blob_id,manifest_blob_id,provenance,materialized_at)
 SELECT 'org','v-'||md5(n::text),'r-'||md5(n::text),'text',md5(n::text),1,'','blob-text','blob-manifest','{}',now()
 FROM generate_series(1,256) n;
INSERT INTO journal_request_claims(organization,family,request_key)
 SELECT organization,'record',id FROM records WHERE organization='org' AND namespace='docs'`); err != nil {
		t.Fatal(err)
	}

	var blocks int
	for _, q := range versionPublicationBatch("org", "version").QueuedQueries {
		var plan []byte
		if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON) "+q.SQL, q.Arguments...).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		blocks += queueWorkBlocks(t, plan)
	}
	var key string
	if err := tx.QueryRow(ctx, `SELECT request_key FROM journal_request_claims
 WHERE organization='org' AND family='record' AND request_key='target'`).Scan(&key); err != nil {
		t.Fatalf("missing publication claim for target: %v", err)
	}
	t.Logf("single Version publication locks touched %d shared buffers", blocks)
	// Allow a scan of all 256 rows, but never one scan per row.
	if blocks > 2048 {
		t.Fatalf("single Version publication locks touched %d buffers, want at most 2048", blocks)
	}
}

func TestSaveSegmentationPurgeFailureRollsBackProgress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := segmentWritePool(t, ctx, 1, nil)
	const org, version = "segments", "version"
	seedSegmentWriteVersion(t, ctx, pool, org, "corpus", "record", version)
	result := buildTestSegmentation(org, version, "recipe", 2)
	store := ProjectionStore{Pool: pool}

	if _, err := pool.Exec(ctx, `
CREATE FUNCTION fail_purge_enqueue() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (
  SELECT FROM record_versions v
  JOIN segmentations s ON (s.organization,s.version_id)=(v.organization,v.id)
  WHERE (v.organization,v.id)=(NEW.organization,NEW.version_id)
    AND v.segmented_at IS NOT NULL AND s.modality_mask IS NOT NULL
 ) THEN
  RAISE EXCEPTION 'segmentation progress is missing';
 END IF;
 RAISE EXCEPTION 'injected purge enqueue failure';
END $$;
CREATE TRIGGER fail_purge_enqueue BEFORE INSERT ON projection_purge_candidates
 FOR EACH ROW EXECUTE FUNCTION fail_purge_enqueue()`); err != nil {
		t.Fatal(err)
	}
	var pgErr *pgconn.PgError
	if err := store.SaveSegmentation(ctx, org, result); !errors.As(err, &pgErr) || pgErr.Message != "injected purge enqueue failure" {
		t.Fatalf("SaveSegmentation error = %v, want purge enqueue failure after progress", err)
	}

	var hasProgress, hasSegmentation bool
	err := pool.QueryRow(ctx, `SELECT segmented_at IS NOT NULL,
 EXISTS(SELECT FROM segmentations s WHERE (s.organization,s.id)=($1,$3))
 FROM record_versions WHERE (organization,id)=($1,$2)`, org, version, result.ID).Scan(&hasProgress, &hasSegmentation)
	if err != nil || hasProgress || hasSegmentation {
		t.Fatalf("after failed enqueue progress=%v segmentation=%v err=%v, want neither", hasProgress, hasSegmentation, err)
	}

	if _, err = pool.Exec(ctx, "DROP TRIGGER fail_purge_enqueue ON projection_purge_candidates"); err != nil {
		t.Fatal(err)
	}
	if err = store.SaveSegmentation(ctx, org, result); err != nil {
		t.Fatalf("retry after failed enqueue: %v", err)
	}
	var queued bool
	err = pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM projection_purge_candidates WHERE (organization,version_id)=($1,$2))`, org, version).Scan(&queued)
	if err != nil || !queued {
		t.Fatalf("after retry purge queued=%v err=%v, want queued", queued, err)
	}
}

// The purge race test needs to enqueue independently of segmentation.
func enqueueProjectionPurge(ctx context.Context, tx pgx.Tx, organization, version string) error {
	_, err := tx.Exec(ctx, enqueueProjectionPurgeSQL, organization, version)
	return err
}
