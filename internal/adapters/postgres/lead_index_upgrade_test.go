package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

func TestLeadIndexUpgradePreservesLegacyLookups(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := queueWorkPool(t, ctx)
	migrateThrough(t, ctx, pool, "20261204T1216Z_queue_dirty_repair.sql")
	seedQueueCorpus(t, ctx, pool, "example")
	seedQueueRecord(t, ctx, pool, "example", "record", "version", "slot", "queued", 1, false)
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`
INSERT INTO segmentations(organization,id,version_id,recipe,digest)
 SELECT 'example',i::text,'version',i::text,'digest' FROM generate_series(1,4096) i;
INSERT INTO segments(organization,id,segmentation_id,version_id,part_key,start_offset,end_offset,text_sha256,derivation)
 SELECT 'example',i||'-'||j,i::text,'version','body',0,1,'hash',
 CASE WHEN j=0 THEN '{"region":{}}'::jsonb ELSE jsonb_build_object('ordinal',j/2+1) END
 FROM generate_series(1,4096) i CROSS JOIN generate_series(0,4) j;
CREATE INDEX segments_lead ON segments(organization,segmentation_id,coalesce((derivation->>'ordinal')::integer,0),id)
 WHERE derivation->'region' IS NULL;
CREATE INDEX serving_segment_digests ON segments(organization,id)
 INCLUDE (version_id,segmentation_id,text_sha256);`)

	const physicalFiles = `SELECT ARRAY(SELECT pg_relation_filenode(rel) FROM
 unnest(ARRAY['records'::regclass,'record_versions'::regclass,'segmentations'::regclass]) rel)`
	var before, after []uint32
	if err := pool.QueryRow(ctx, physicalFiles).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, physicalFiles).Scan(&after); err != nil {
		t.Fatal(err)
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("migration rewrote a table: file nodes were %v, now %v", before, after)
		}
	}
	var configured int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class
 WHERE oid IN ('records'::regclass,'record_versions'::regclass) AND 'fillfactor=75'=ANY(reloptions)`).Scan(&configured); err != nil || configured != 2 {
		t.Fatalf("tables with fillfactor=75: %d, want 2 (err=%v)", configured, err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var retired bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('segments_lead') IS NULL AND to_regclass('serving_segment_digests') IS NULL").Scan(&retired); err != nil || !retired {
		t.Fatalf("legacy lead and digest indexes retired = %t, err=%v", retired, err)
	}
	// One row has the new header value. The legacy row has an earlier region
	// and a tie between its first text segments.
	exec(`UPDATE segmentations SET lead_segment_id='2-1' WHERE organization='example' AND id='2';
UPDATE segments SET derivation='{"ordinal":1}' WHERE organization='example' AND id='1-2';
ANALYZE segmentations;
ANALYZE segments;`)
	store := ProjectionStore{Pool: pool}
	leads, err := store.LeadSegments(ctx, "example", []content.LeadSegmentRef{
		{VersionID: "version", SegmentationID: "1"},
		{VersionID: "version", SegmentationID: "2"},
		{VersionID: "different-version", SegmentationID: "3"},
	})
	if err != nil || len(leads) != 2 || leads["1"] != "1-1" || leads["2"] != "2-1" {
		t.Fatalf("lead IDs = %v, want exactly the two matching text segments (err=%v)", leads, err)
	}

	rows, err := pool.Query(ctx, `EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF)
SELECT lead.id FROM unnest(ARRAY['example','example'],ARRAY['version','version'],ARRAY['1','2'])
 AS req(organization,version_id,segmentation_id)
`+leadSegmentLookupSQL)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(lines, "\n")
	_, legacyScan, _ := strings.Cut(plan, "Index Scan using segments_by_segmentation")
	legacyScan, _, _ = strings.Cut(legacyScan, "\n")
	pointLookup := strings.Contains(plan, "Index Scan using segments_pkey")
	if !pointLookup || !strings.Contains(legacyScan, "loops=1)") || strings.Contains(plan, "Seq Scan on segments") {
		t.Fatalf("expected point lookups by Segment ID and one indexed legacy fallback:\n%s", plan)
	}
	t.Log(plan)
}
