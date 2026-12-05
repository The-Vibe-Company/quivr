package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The publisher must keep the global fence until both representations have
// finished. A blocked dictionary pin gives the cutoff a deterministic point
// at which to contend with a real SaveProjectionMetadataBatch transaction.
func TestFacetPublicationFencesLegacyCutoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := facetConcurrencyPool(t, ctx)
	publish := func(version string) error {
		return (RecordStore{Pool: pool}).SaveProjectionMetadataBatch(ctx, "fixture", "generation",
			[]retrieval.VersionMetadata{{VersionID: version, Values: map[string]any{"category": "shared"}}})
	}
	if err := publish("older"); err != nil {
		t.Fatal(err)
	}
	execFacetConcurrency(t, ctx, pool, `SELECT retire_legacy_facet_scope('fixture','corpus','generation')`)
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}

	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err := blocker.Exec(ctx, `SELECT FROM facet_values WHERE value='"shared"'::jsonb FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	published := make(chan error, 1)
	go func() { published <- publish("newer") }()
	blockedBy := func(sql string, done <-chan error) {
		t.Helper()
		for {
			select {
			case err := <-done:
				t.Fatalf("%s returned before its fence was released: %v", sql, err)
			default:
			}
			var waiting bool
			err := pool.QueryRow(ctx, `SELECT EXISTS (
 SELECT FROM pg_stat_activity WHERE datname=current_database()
 AND query LIKE $1 AND cardinality(pg_blocking_pids(pid))>0
)`, sql+"%").Scan(&waiting)
			if err != nil {
				t.Fatal(err)
			}
			if waiting {
				return
			}
		}
	}
	blockedBy("INSERT INTO projection_metadata", published)
	cutoff := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, `SELECT finish_legacy_facet_retirement()`)
		cutoff <- err
	}()
	blockedBy("SELECT finish_legacy_facet_retirement()", cutoff)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, result := range []<-chan error{published, cutoff} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	var retired bool
	var compact, legacy int
	if err := pool.QueryRow(ctx, `SELECT retired,
 (SELECT count(*) FROM facet_postings p JOIN facet_versions v USING (scope_id,version_int)
  JOIN facet_values d USING (scope_id,field_id,val_id)
  WHERE v.version_id IN ('older','newer') AND d.value='"shared"'::jsonb),
 (SELECT count(*) FROM projection_metadata_filter_values) FROM facet_legacy_retirement`).Scan(&retired, &compact, &legacy); err != nil {
		t.Fatal(err)
	}
	if !retired || compact != 2 || legacy != 0 {
		t.Fatalf("retired=%t compact postings=%d legacy rows=%d", retired, compact, legacy)
	}
}

// A skipped prune must neither delete a concurrent publication's dictionary
// row nor strand the last value when no writer actually keeps using it.
func TestFacetPruneRechecksPinnedDictionaryValue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := facetConcurrencyPool(t, ctx)
	for _, reused := range []bool{false, true} {
		version := "older"
		if reused {
			version = "newer"
		}
		if err := (RecordStore{Pool: pool}).SaveProjectionMetadataBatch(ctx, "fixture", "generation",
			[]retrieval.VersionMetadata{{VersionID: "older", Values: map[string]any{"category": version}}}); err != nil {
			t.Fatal(err)
		}
		pin, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer pin.Rollback(ctx)
		if _, err := pin.Exec(ctx, `SELECT FROM facet_values WHERE value=to_jsonb($1::text) FOR KEY SHARE`, version); err != nil {
			t.Fatal(err)
		}
		execFacetConcurrency(t, ctx, pool, `DELETE FROM projection_metadata WHERE version_id='older'`)
		if reused {
			if err := (RecordStore{Pool: pool}).SaveProjectionMetadataBatch(ctx, "fixture", "generation",
				[]retrieval.VersionMetadata{{VersionID: "newer", Values: map[string]any{"category": version}}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := pin.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := (PurgeStore{Pool: pool}).PruneFacetValues(ctx); err != nil {
			t.Fatal(err)
		}
		var values, postings, pending int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM facet_values WHERE value=to_jsonb($1::text)),
 (SELECT count(*) FROM facet_postings JOIN facet_values USING (scope_id,field_id,val_id) WHERE value=to_jsonb($1::text)),
 (SELECT count(*) FROM facet_value_prunes)`, version).Scan(&values, &postings, &pending); err != nil {
			t.Fatal(err)
		}
		want := 0
		if reused {
			want = 1
		}
		if values != want || postings != want || pending != 0 {
			t.Fatalf("reused=%t: values=%d postings=%d pending=%d, want %d values and postings and zero pending", reused, values, postings, pending, want)
		}
	}
}

func TestFacetReplayLeavesPublishedDictionaryValueShareable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := facetConcurrencyPool(t, ctx)
	if err := (RecordStore{Pool: pool}).SaveProjectionMetadata(ctx, "fixture", "older", "generation",
		map[string]any{"category": "shared"}); err != nil {
		t.Fatal(err)
	}

	replay, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Rollback(ctx)
	if _, err := replay.Exec(ctx, `UPDATE projection_metadata SET data=data WHERE version_id='older'`); err != nil {
		t.Fatal(err)
	}

	// An INSERT trigger in a competing mixed upsert must be able to pin the
	// value while the replay's UPDATE trigger still holds its locks.
	var valID int
	if err := pool.QueryRow(ctx, `SELECT val_id FROM facet_values
 WHERE value='"shared"'::jsonb FOR KEY SHARE NOWAIT`).Scan(&valID); err != nil {
		t.Fatalf("pin value during an uncommitted replay: %v", err)
	}
}

func facetConcurrencyPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	pool := queueWorkPool(t, ctx)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatal(err)
	}
	execFacetConcurrency(t, ctx, pool, `INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
VALUES ('fixture','corpus','fixture','','Fixture','{}');
INSERT INTO projection_generations(id,collection,profile_version,active) VALUES ('generation','Fixture','fixture',true);
INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES ('fixture','corpus','generation');
INSERT INTO records(organization,id,corpus_id,namespace,record_key,desired_version_id)
VALUES ('fixture','old','corpus','source','old','older'),('fixture','new','corpus','source','new','newer');
INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
SELECT organization,id,'slot',id,desired_version_id,1,'','{}' FROM records;`)
	return pool
}

func execFacetConcurrency(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string) {
	t.Helper()
	if _, err := pool.Exec(ctx, query); err != nil {
		t.Fatalf("fixture statement failed: %v", err)
	}
}
