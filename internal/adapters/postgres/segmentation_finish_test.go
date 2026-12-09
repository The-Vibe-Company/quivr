package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestSaveSegmentationPurgeFailureRollsBackProgress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tracer := &segmentWriteTracer{}
	pool := segmentWritePool(t, ctx, 1, tracer)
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
	tracer.Reset()
	if err = store.SaveSegmentation(ctx, org, result); err != nil {
		t.Fatalf("retry after failed enqueue: %v", err)
	}
	if _, _, trips := tracer.Snapshot(); trips > 5 {
		t.Fatalf("fresh segmentation used %d exchanges excluding transaction control, want at most 5", trips)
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
