package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Block a publisher at the scope fence and observe retirement waiting for it.
func TestFacetPublicationFencesLegacyCutoff(t *testing.T) {
	t.Parallel()
	for _, cutoff := range []struct {
		name, sql, retired string
		legacy             int
	}{
		{"scope", "SELECT retire_legacy_facet_scope('fixture','corpus','generation')", "(SELECT legacy_retired FROM facet_scopes)", 3},
		{"global", "SELECT finish_legacy_facet_retirement()", "(SELECT retired FROM facet_legacy_retirement)", 0},
	} {
		t.Run(cutoff.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			pool := facetConcurrencyPool(t, ctx)
			store := RecordStore{Pool: pool}
			values := map[string]any{"category": "shared"}
			if err := store.SaveProjectionMetadata(ctx, "fixture", "older", "generation", values); err != nil {
				t.Fatal(err)
			}
			if cutoff.name == "global" {
				execFacetConcurrency(t, ctx, pool, "SELECT retire_legacy_facet_scope('fixture','corpus','generation')")
				if err := EnsureIndexes(ctx, pool); err != nil {
					t.Fatal(err)
				}
			}

			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback(ctx)
			if _, err := blocker.Exec(ctx, `SELECT pg_advisory_xact_lock(642007,scope_id) FROM facet_scopes`); err != nil {
				t.Fatal(err)
			}
			observer, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
			if err != nil {
				t.Fatal(err)
			}
			defer observer.Close(context.WithoutCancel(ctx))
			published := make(chan error, 2)
			for _, version := range []string{"newer", "latest"} {
				go func() { published <- store.SaveProjectionMetadata(ctx, "fixture", version, "generation", values) }()
			}
			awaitFacetBlock(t, ctx, observer, "INSERT INTO projection_metadata", 2, published)
			retirement := make(chan error, 1)
			go func() {
				_, err := pool.Exec(ctx, cutoff.sql)
				retirement <- err
			}()
			awaitFacetBlock(t, ctx, observer, cutoff.sql, 1, retirement)
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			for _, result := range []<-chan error{published, published, retirement} {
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
			if err := pool.QueryRow(ctx, `SELECT `+cutoff.retired+`,
 (SELECT count(*) FROM facet_postings p JOIN facet_versions v USING (scope_id,version_int)
  JOIN facet_values d USING (scope_id,field_id,val_id)
  WHERE v.version_id IN ('older','newer','latest') AND d.value='"shared"'::jsonb),
 (SELECT count(*) FROM projection_metadata_filter_values)`).Scan(&retired, &compact, &legacy); err != nil {
				t.Fatal(err)
			}
			if !retired || compact != 3 || legacy != cutoff.legacy {
				t.Fatalf("retired=%t compact postings=%d legacy rows=%d, want true, 3, %d", retired, compact, legacy, cutoff.legacy)
			}
		})
	}
}

func awaitFacetBlock(t *testing.T, ctx context.Context, conn *pgx.Conn, sql string, count int, done <-chan error) {
	t.Helper()
	for {
		select {
		case err := <-done:
			t.Fatalf("%s returned before its fence was released: %v", sql, err)
		default:
		}
		var waiting int
		err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
 AND query LIKE $1 AND cardinality(pg_blocking_pids(pid))>0`, sql+"%").Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting == count {
			return
		}
	}
}

// A skipped prune must neither delete a concurrent publication's dictionary
// row nor strand the last value when no writer actually keeps using it.
func TestFacetPruneRechecksPinnedDictionaryValue(t *testing.T) {
	t.Parallel()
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
		if _, err := pin.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(642007,scope_id) FROM facet_scopes`); err != nil {
			t.Fatal(err)
		}
		execFacetConcurrency(t, ctx, pool, `DELETE FROM projection_metadata WHERE version_id='older'`)
		if err := (PurgeStore{Pool: pool}).PruneFacetValues(ctx); err != nil {
			t.Fatal(err)
		}
		var deferred int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM facet_value_prunes`).Scan(&deferred); err != nil || deferred != 1 {
			t.Fatalf("busy scope has %d prune receipts, want 1: %v", deferred, err)
		}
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

func TestFacetReplayPreservesIndexedTuples(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := facetConcurrencyPool(t, ctx)
	store := RecordStore{Pool: pool}
	publish := func() {
		t.Helper()
		if err := store.SaveProjectionMetadata(ctx, "fixture", "older", "generation", map[string]any{
			"category": "shared", "status": "ready",
		}); err != nil {
			t.Fatal(err)
		}
	}
	tuples := func() (string, []string, []string) {
		t.Helper()
		var source string
		var compact, legacy []string
		if err := pool.QueryRow(ctx, `SELECT ctid::text,
 ARRAY(SELECT ctid::text FROM facet_postings ORDER BY field_id),
 ARRAY(SELECT ctid::text FROM projection_metadata_filter_values ORDER BY field)
 FROM projection_metadata WHERE version_id='older'`).Scan(&source, &compact, &legacy); err != nil {
			t.Fatal(err)
		}
		return source, compact, legacy
	}
	publish()
	source, compact, legacy := tuples()
	if len(compact) != 2 || len(legacy) != 2 {
		t.Fatalf("initial publication produced %d compact and %d legacy postings, want 2 each", len(compact), len(legacy))
	}
	publish()
	replayed, compactReplay, legacyReplay := tuples()
	if replayed != source || !slices.Equal(compactReplay, compact) || !slices.Equal(legacyReplay, legacy) {
		t.Fatalf("unchanged replay rewrote source or postings: %v/%v/%v → %v/%v/%v",
			source, compact, legacy, replayed, compactReplay, legacyReplay)
	}
	execFacetConcurrency(t, ctx, pool, `UPDATE projection_metadata SET compact_indexed=false WHERE version_id='older';
 DELETE FROM facet_postings`)
	publish()
	var indexed bool
	var postings int
	if err := pool.QueryRow(ctx, `SELECT compact_indexed,(SELECT count(*) FROM facet_postings)
 FROM projection_metadata WHERE version_id='older'`).Scan(&indexed, &postings); err != nil || !indexed || postings != 2 {
		t.Fatalf("pending replay indexed=%t and wrote %d compact postings, want true and 2: %v", indexed, postings, err)
	}
}

func TestFacetPublisherRejectsDictionaryFromStaleSnapshot(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool := facetConcurrencyPool(t, ctx)
	store := RecordStore{Pool: pool}
	if err := store.SaveProjectionMetadata(ctx, "fixture", "older", "generation", map[string]any{"category": "shared"}); err != nil {
		t.Fatal(err)
	}

	stale, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Rollback(ctx)
	var oldID int
	if err := stale.QueryRow(ctx, `SELECT val_id FROM facet_values WHERE value='"shared"'`).Scan(&oldID); err != nil {
		t.Fatal(err)
	}
	execFacetConcurrency(t, ctx, pool, `DELETE FROM projection_metadata WHERE version_id='older'`)
	var values int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM facet_values`).Scan(&values); err != nil || values != 0 {
		t.Fatalf("prune left %d dictionary values, want zero: %v", values, err)
	}
	_, err = stale.Exec(ctx, `INSERT INTO projection_metadata(organization,version_id,generation_id,data)
 VALUES ('fixture','newer','generation','{"category":"shared"}')`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
		t.Fatalf("stale snapshot with retired dictionary ID %d: got %v, want serialization failure", oldID, err)
	}
}

func TestFacetPublisherRejectsDictionaryAddedAfterSnapshot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		skipAllocation bool
	}{
		{name: "concurrent insert"},
		{name: "incomplete allocation", skipAllocation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			pool := facetConcurrencyPool(t, ctx)
			store := RecordStore{Pool: pool}
			if err := store.SaveProjectionMetadata(ctx, "fixture", "older", "generation", map[string]any{"category": "shared"}); err != nil {
				t.Fatal(err)
			}
			if tc.skipAllocation {
				// PostgreSQL normally rejects the invisible unique conflict
				// itself. Suppress the stale insert to exercise the publisher's
				// own check after allocation returns with a missing field.
				execFacetConcurrency(t, ctx, pool, `CREATE FUNCTION skip_stale_facet_field() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF current_setting('transaction_isolation') = 'repeatable read' THEN RETURN NULL; END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER skip_stale_facet_field BEFORE INSERT ON facet_fields
FOR EACH ROW WHEN (NEW.field = 'status') EXECUTE FUNCTION skip_stale_facet_field();`)
			}

			stale, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
			if err != nil {
				t.Fatal(err)
			}
			defer stale.Rollback(ctx)
			if _, err := stale.Exec(ctx, `SELECT pg_current_snapshot()`); err != nil {
				t.Fatal(err)
			}

			if err := store.SaveProjectionMetadata(ctx, "fixture", "newer", "generation", map[string]any{"status": "ready"}); err != nil {
				t.Fatal(err)
			}
			_, err = stale.Exec(ctx, `INSERT INTO projection_metadata(organization,version_id,generation_id,data)
VALUES ('fixture','latest','generation','{"status":"ready"}')`)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "40001" {
				t.Fatalf("publishing status=ready from a snapshot predating its dictionary entry: got %v, want SQLSTATE 40001", err)
			}
			if tc.skipAllocation && pgErr.Message != "facet dictionary changed during publication" {
				t.Fatalf("incomplete dictionary allocation returned %q, want the publication guard error", pgErr.Message)
			}
		})
	}
}

func TestFacetIDExhaustionKeepsCanonicalPublication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, exhaust string
	}{
		{"value", "SELECT setval('facet_value_ids',-2147483648,true)"},
		{"version", "SELECT setval('facet_versions_version_int_seq',9223372036854775807,true)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			pool := facetConcurrencyPool(t, ctx)
			store := RecordStore{Pool: pool}
			if err := store.SaveProjectionMetadata(ctx, "fixture", "older", "generation", map[string]any{"category": "shared"}); err != nil {
				t.Fatal(err)
			}
			execFacetConcurrency(t, ctx, pool, tc.exhaust)
			pool.Reset() // No backend may reuse dictionary IDs cached before setval.
			if err := store.SaveProjectionMetadata(ctx, "fixture", "newer", "generation", map[string]any{
				"category": "shared", "status": "ready",
			}); err != nil {
				t.Fatal(err)
			}
			var unavailable bool
			var canonical, legacy, fields, values, mappings, postings int
			if err := pool.QueryRow(ctx, `SELECT compact_unavailable,
 (SELECT count(*) FROM projection_metadata WHERE version_id='newer' AND data->>'status'='ready'),
 (SELECT count(*) FROM projection_metadata_filter_values WHERE version_id='newer'),
 (SELECT count(*) FROM facet_fields),
 (SELECT count(*) FROM facet_values),
 (SELECT count(*) FROM facet_versions),
 (SELECT count(*) FROM facet_postings)
 FROM facet_scopes`).Scan(&unavailable, &canonical, &legacy, &fields, &values, &mappings, &postings); err != nil {
				t.Fatal(err)
			}
			if !unavailable || canonical != 1 || legacy != 2 || fields != 1 || values != 1 || mappings != 1 || postings != 1 {
				t.Fatalf("scope unavailable=%t, canonical=%d, legacy=%d, compact fields/values/mappings/postings=%d/%d/%d/%d, want true, 1, 2, 1/1/1/1",
					unavailable, canonical, legacy, fields, values, mappings, postings)
			}
		})
	}
}

func facetConcurrencyPool(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	pool := indexedAdapterPool(t, ctx)
	execFacetConcurrency(t, ctx, pool, `INSERT INTO corpora(organization,id,request_key,canonical_request,name,retrieval)
VALUES ('fixture','corpus','fixture','','Fixture','{}');
INSERT INTO projection_generations(id,collection,profile_version,active) VALUES ('generation','Fixture','fixture',true);
INSERT INTO corpus_projection_routes(organization,corpus_id,generation_id) VALUES ('fixture','corpus','generation');
INSERT INTO records(organization,id,corpus_id,namespace,record_key,desired_version_id)
VALUES ('fixture','old','corpus','source','old','older'),('fixture','new','corpus','source','new','newer'),
       ('fixture','latest','corpus','source','latest','latest');
INSERT INTO accepted_revisions(organization,record_id,slot,digest,version_id,acceptance_order,source_position,command)
SELECT organization,id,'slot',id,desired_version_id,1,'','{}' FROM records;
INSERT INTO change_journal_publication(singleton,parallel) VALUES(true,true)
ON CONFLICT(singleton) DO UPDATE SET parallel=true;`)
	return pool
}

func execFacetConcurrency(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string) {
	t.Helper()
	if _, err := pool.Exec(ctx, query); err != nil {
		t.Fatalf("fixture statement failed: %v", err)
	}
}

// Rows written inside a PL/pgSQL exception block carry the subtransaction's
// XID, so comparing xmin with the top-level XID shows which path allocated
// them. Far from every ID bound, new dictionary keys must not enter one.
func TestFacetDictionaryAllocationAvoidsSubtransactionFarFromExhaustion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, setup    string
		subtransaction bool
	}{
		{"far from bounds", "", false},
		{"value IDs near bound", "SELECT setval('facet_value_ids',-2147483648+1024,true)", true},
		{"field IDs near bound", "SELECT setval('facet_field_ids',-2147483648+1024,true)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			pool := facetConcurrencyPool(t, ctx)
			if tc.setup != "" {
				execFacetConcurrency(t, ctx, pool, tc.setup)
				pool.Reset() // No backend may reuse dictionary IDs cached before setval.
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, `INSERT INTO projection_metadata(organization,version_id,generation_id,data)
VALUES ('fixture','newer','generation','{"published_at":"2026-01-02T03:04:05.678Z","category":"fresh"}')`); err != nil {
				t.Fatal(err)
			}
			var top string
			var values, inTop, mapped, unavailable int
			if err := tx.QueryRow(ctx, `SELECT pg_current_xact_id()::xid::text,
 (SELECT count(*) FROM facet_values),
 (SELECT count(*) FROM facet_values WHERE xmin::text=pg_current_xact_id()::xid::text),
 (SELECT count(*) FROM facet_versions),
 (SELECT count(*) FROM facet_scopes WHERE compact_unavailable)`).Scan(&top, &values, &inTop, &mapped, &unavailable); err != nil {
				t.Fatal(err)
			}
			if values != 2 || mapped != 1 || unavailable != 0 {
				t.Fatalf("compact values/mappings/unavailable scopes=%d/%d/%d, want 2/1/0", values, mapped, unavailable)
			}
			if got := inTop != values; got != tc.subtransaction {
				t.Fatalf("dictionary allocated in a subtransaction=%t (%d of %d values outside top-level XID %s), want %t",
					got, values-inTop, values, top, tc.subtransaction)
			}
			// Exact instants stay distinct dictionary keys: range filters read
			// date_epoch_ms at millisecond precision.
			var epoch int64
			if err := tx.QueryRow(ctx, `SELECT d.date_epoch_ms FROM facet_values d JOIN facet_fields f USING (scope_id,field_id)
 WHERE f.field='published_at'`).Scan(&epoch); err != nil {
				t.Fatal(err)
			}
			if want := int64(1767323045678); epoch != want {
				t.Fatalf("published_at date_epoch_ms=%d, want %d", epoch, want)
			}
		})
	}
}
