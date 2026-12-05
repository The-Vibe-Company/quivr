package postgres

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// indexDefinition contains an installation-wide performance index. Predicates
// use PostgreSQL's canonical pg_get_expr spelling so an existing index can be
// checked before reuse or recovery. These definitions are trusted engine SQL.
type indexDefinition struct {
	Name, Table string
	Columns     []string
	Include     []string
	Predicate   string
	// ExpressionKeys is the complete key list in pg_get_indexdef spelling.
	// Expression indexes compare the full definition, including key options.
	ExpressionKeys string
}

var concurrentIndexes = []indexDefinition{
	{Name: "audit_events_by_actor_id", Table: "audit_events", ExpressionKeys: "organization, " + auditActorExpression + ", id"},
	{Name: "parallel_queue_observations_by_age", Table: "parallel_queue_observations", Columns: []string{"dirty_since"}, Predicate: "(revision <> applied_revision)"},
	{Name: "change_events_by_corpus", Table: "change_events", Columns: []string{"organization", "corpus_id", "sequence"}},
	{Name: "segments_by_segmentation", Table: "segments", Columns: []string{"organization", "segmentation_id"}},
	// Keep ACL arrays and Segment derivations off btree pages. The hot
	// fence reads those facts through point lookups on the table.
	{Name: "serving_record_versions", Table: "record_versions", Columns: []string{"organization", "id"}, Include: []string{"record_id", "slot", "baseline_ready", "quarantined"}},
	{Name: "serving_segmentations", Table: "segmentations", Columns: []string{"organization", "id"}, Include: []string{"version_id", "segment_count", "lead_segment_id"}},
	{Name: "serving_segment_digests", Table: "segments", Columns: []string{"organization", "id"}, Include: []string{"version_id", "segmentation_id", "text_sha256"}},
	{Name: "projection_purges_cleanup_due", Table: "projection_purges", Columns: []string{"noticed_at"}, Predicate: "((purged_at IS NULL) OR (cleanup_stage < 3))"},
	{Name: "queue_enrichment_pending", Table: "queue_enrichment_records", Columns: []string{"organization", "version_id"}, Predicate: "pending"},
	{Name: "queue_versions_by_record", Table: "record_versions", Columns: []string{"organization", "record_id"}, Predicate: "((NOT baseline_ready) AND (NOT quarantined) AND (processing = ANY (ARRAY['queued'::text, 'running'::text, 'retrying'::text])))"},
	{Name: "queue_metric_receipts_by_record", Table: "ingestion_receipts", Columns: []string{"organization", "record_id"}, Predicate: "(state = 'pending'::text)"},
	{Name: "queue_receipts_by_record", Table: "ingestion_receipts", Columns: []string{"organization", "record_id"}, Predicate: "((route_family = 'ingestion'::text) AND (state = 'pending'::text))"},
	{Name: "queue_evaluations_by_record", Table: "ingestion_evaluations", Columns: []string{"organization", "record_id"}, Predicate: "(state = 'queued'::text)"},
	{Name: "queue_serving_by_record", Table: "serving_projections", Columns: []string{"organization", "record_id"}, Predicate: "(state = 'queued'::text)"},
	{Name: "queue_alerts_by_record", Table: "evaluation_intents", Columns: []string{"organization", "record_id"}, Predicate: "(state = 'pending'::text)"},
	{Name: "queue_reprocess_by_record", Table: "quarantine_reprocess_items", Columns: []string{"organization", "record_id"}, Predicate: "(phase = ANY (ARRAY['pending'::text, 'renormalizing'::text, 'released'::text]))"},
	{Name: "queue_versions_baseline", Table: "record_versions", Columns: []string{"organization", "id"}, Predicate: "((NOT baseline_ready) AND (NOT quarantined) AND (processing = ANY (ARRAY['queued'::text, 'running'::text, 'retrying'::text])))"},
	{Name: "queue_receipts_pending", Table: "ingestion_receipts", Columns: []string{"organization", "id"}, Predicate: "((route_family = 'ingestion'::text) AND (state = 'pending'::text))"},
	{Name: "queue_evaluations_pending", Table: "ingestion_evaluations", Columns: []string{"organization", "version_id"}, Predicate: "(state = 'queued'::text)"},
	{Name: "queue_serving_pending", Table: "serving_projections", Columns: []string{"organization", "version_id"}, Predicate: "(state = 'queued'::text)"},
	{Name: "queue_scope_records", Table: "records", Columns: []string{"organization", "corpus_id", "id"}},
	{Name: "queue_operations_active", Table: "operations", Columns: []string{"organization", "corpus_id"}, Predicate: "(state = ANY (ARRAY['queued'::text, 'running'::text]))"},
	{Name: "accepted_revisions_version_lookup", Table: "accepted_revisions", Columns: []string{"organization", "version_id"}},
	{Name: "projection_metadata_by_generation", Table: "projection_metadata", Columns: []string{"organization", "generation_id", "version_id"}},
	// Partial predicate scopes this lookup index strictly to generation-plugin
	// presence probes so existing hydration and coverage queries keep
	// projection_coverage_pkey even under empty/stale table statistics.
	{Name: "projection_coverage_by_generation_plugin", Table: "projection_coverage", Columns: []string{"organization", "generation_id", "plugin_id", "version_id"}, Predicate: "(generation_id <> ''::text)"},
	{Name: "ingestion_receipts_by_version", Table: "ingestion_receipts", Columns: []string{"organization", "version_id", "accepted_at"}},
	{Name: "ingestion_receipts_pending_revision", Table: "ingestion_receipts", Columns: []string{"organization", "record_id", "slot"}, Predicate: "(state = 'pending'::text)"},
	{Name: "evaluation_intents_decided_pair", Table: "evaluation_intents", Columns: []string{"organization", "subscription_version_id", "record_version_id", "sequence"}, Predicate: "((kind = 'evaluation'::text) AND (state = 'done'::text) AND (outcome = ANY (ARRAY['matched'::text, 'duplicate'::text, 'no_match'::text, 'no_longer_matches'::text])))"},
	{Name: "records_by_current_version", Table: "records", Columns: []string{"organization", "corpus_id", "current_version_id"}},
	{Name: "projection_metadata_filter_source", Table: "projection_metadata_filter_values", Columns: []string{"organization", "version_id", "generation_id"}},
	{Name: "projection_metadata_filter_values_lookup", Table: "projection_metadata_filter_values", Columns: []string{"organization", "corpus_id", "generation_id", "field", "value", "version_id"}},
	{Name: "projection_metadata_filter_dates_lookup", Table: "projection_metadata_filter_values", Columns: []string{"organization", "corpus_id", "generation_id", "field", "date_epoch_ms", "version_id"}, Predicate: "(date_epoch_ms IS NOT NULL)"},
	{Name: "projection_metadata_filter_pending", Table: "projection_metadata", Columns: []string{"organization", "generation_id", "version_id"}, Predicate: "(NOT filter_indexed)"},
}

// Retire old indexes only after inspecting their replacements as valid and
// compatible. Missing old indexes are a no-op. An incompatible object with
// the same name still fails closed.
var retiredIndexes = []struct {
	Index       indexDefinition
	Replacement indexDefinition
}{
	{
		Index:       indexDefinition{Name: "accepted_revisions_by_version", Table: "accepted_revisions", Columns: []string{"organization", "version_id"}, Predicate: "(accepted_at IS NOT NULL)"},
		Replacement: indexDefinition{Name: "accepted_revisions_version_lookup", Table: "accepted_revisions", Columns: []string{"organization", "version_id"}},
	},
	{
		Index:       indexDefinition{Name: "segments_lead", Table: "segments", ExpressionKeys: "organization, segmentation_id, COALESCE(((derivation ->> 'ordinal'::text))::integer, 0), id", Predicate: "((derivation -> 'region'::text) IS NULL)"},
		Replacement: indexDefinition{Name: "segments_by_segmentation", Table: "segments", Columns: []string{"organization", "segmentation_id"}},
	},
}

// Index setup errors let the CLI report operator actions without logging raw
// database diagnostics, which can contain deployment credentials or data.
var (
	ErrIndexSetup    = errors.New("concurrent index setup failed; background maintenance will retry")
	ErrIndexBusy     = errors.New("another database setup is running")
	ErrIndexConflict = errors.New("concurrent index definition conflicts with an existing object")
)

// Reserved independently of schema migrations: a build waiting for an older
// writer must not prevent another process from applying required migrations.
const indexAdvisoryLock int64 = 642004

//go:embed metadata_catalog_sync.sql
var metadataCatalogSync string

// Synchronization is optional performance maintenance, outside the declarative
// schema expansion. Install it atomically before any source is marked indexed.
// A canceled attempt leaves all unpopulated sources on the bounded read path.
func ensureMetadataCatalogSync(ctx context.Context, conn *pgx.Conn) error {
	// The statement triggers replace an earlier per-row trigger of the same
	// name; transition tables tell the two generations apart. The first keeps
	// that name and function so earlier binaries still find it installed.
	var installed bool
	if err := conn.QueryRow(ctx, `SELECT count(*)=4 FROM pg_trigger
 WHERE tgrelid='projection_metadata'::regclass AND tgenabled='O' AND NOT tgisinternal AND (
  (tgname='projection_metadata_filter_mark' AND tgfoid=to_regprocedure('projection_metadata_filter_mark()') AND tgtype&1=1)
  OR (tgname IN ('projection_metadata_filter_sync','projection_metadata_filter_sync_update') AND tgnewtable IS NOT NULL
      AND tgfoid=to_regprocedure('projection_metadata_filter_sync()') AND tgtype&1=0)
  OR (tgname='projection_metadata_filter_sync_delete' AND tgoldtable IS NOT NULL
      AND tgfoid=to_regprocedure('projection_metadata_filter_sync()') AND tgtype&1=0))`).Scan(&installed); err != nil {
		return err
	}
	if installed {
		return nil
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout='2s'; SET LOCAL statement_timeout='5s'`); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, metadataCatalogSync); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// EnsureIndexes runs resumable index work after schema migrations commit. Each
// build preserves concurrent writes, reuses a matching valid index, and repairs
// the invalid catalog entry PostgreSQL can leave after a canceled build.
func EnsureIndexes(ctx context.Context, pool *pgxpool.Pool) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrIndexSetup, err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	pooled, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	// A dedicated session keeps settings and the session lock out of the pool.
	conn := pooled.Hijack()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		conn.Close(cleanup)
	}()
	if _, err := conn.Exec(ctx, "SET lock_timeout = '0'; SET statement_timeout = '30min'"); err != nil {
		return err
	}
	var locked bool
	// Only one live process maintains indexes. Other processes retry promptly
	// instead of waiting on this session for the duration of its index work.
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", indexAdvisoryLock).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return ErrIndexBusy
	}
	if err := ensureMetadataCatalogSync(ctx, conn); err != nil {
		return err
	}
	inspect := func(index indexDefinition) (found, valid, matches bool, err error) {
		err = conn.QueryRow(ctx, `SELECT COALESCE(i.indisvalid, false), COALESCE(
 i.indrelid=to_regclass($2) AND am.amname='btree' AND NOT i.indisunique AND
 CASE WHEN $5<>'' THEN pg_get_indexdef(c.oid)=format('CREATE INDEX %I ON %I.%I USING btree (%s)%s%s',
  c.relname, ns.nspname, tab.relname, $5,
  CASE WHEN cardinality($6::text[])>0 THEN ' INCLUDE (' ||
   (SELECT string_agg(quote_ident(col), ', ' ORDER BY n) FROM unnest($6::text[]) WITH ORDINALITY AS included(col,n)) || ')' ELSE '' END,
  CASE WHEN $4='' THEN '' ELSE ' WHERE ' || $4 END)
 ELSE i.indexprs IS NULL AND i.indnkeyatts=cardinality($3::text[])
 AND NOT EXISTS(SELECT FROM unnest(i.indkey) WITH ORDINALITY k(attnum, ordinal)
                JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=k.attnum
                JOIN pg_opclass opc ON opc.oid=i.indclass[k.ordinal::int-1]
                WHERE i.indcollation[k.ordinal::int-1]<>a.attcollation OR NOT opc.opcdefault)
 AND ARRAY(SELECT a.attname::text FROM unnest(i.indkey) WITH ORDINALITY k(attnum, ordinal)
           JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=k.attnum
           ORDER BY k.ordinal)=($3::text[] || $6::text[])
 AND COALESCE(pg_get_expr(i.indpred, i.indrelid), '')=$4 END, false)
FROM pg_class c LEFT JOIN pg_index i ON i.indexrelid=c.oid
LEFT JOIN pg_class tab ON tab.oid=i.indrelid
LEFT JOIN pg_namespace ns ON ns.oid=tab.relnamespace
LEFT JOIN pg_am am ON am.oid=c.relam WHERE c.oid=to_regclass($1)`,
			index.Name, index.Table, index.Columns, index.Predicate, index.ExpressionKeys, index.Include).Scan(&valid, &matches)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, false, nil
		}
		if err != nil {
			return false, false, false, err
		}
		return true, valid, matches, nil
	}
	for _, index := range concurrentIndexes {
		found, valid, matches, err := inspect(index)
		if err != nil {
			return fmt.Errorf("inspect index %s: %w", index.Name, err)
		}
		if found {
			if !matches {
				return fmt.Errorf("index %s has an incompatible definition; inspect and rename the conflicting object: %w", index.Name, ErrIndexConflict)
			}
			if valid {
				continue
			}
			if _, err := conn.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+pgx.Identifier{index.Name}.Sanitize()); err != nil {
				return fmt.Errorf("recover index %s: %w", index.Name, err)
			}
		}
		columns := make([]string, len(index.Columns))
		for n, column := range index.Columns {
			columns[n] = pgx.Identifier{column}.Sanitize()
		}
		keys := strings.Join(columns, ", ")
		if index.ExpressionKeys != "" {
			keys = index.ExpressionKeys
		}
		sql := "CREATE INDEX CONCURRENTLY IF NOT EXISTS " + pgx.Identifier{index.Name}.Sanitize() +
			" ON " + pgx.Identifier{index.Table}.Sanitize() + " (" + keys + ")"
		if len(index.Include) > 0 {
			included := make([]string, len(index.Include))
			for n, column := range index.Include {
				included[n] = pgx.Identifier{column}.Sanitize()
			}
			sql += " INCLUDE (" + strings.Join(included, ", ") + ")"
		}
		if index.Predicate != "" {
			sql += " WHERE " + index.Predicate
		}
		if _, err := conn.Exec(ctx, sql); err != nil {
			return fmt.Errorf("build index %s: %w", index.Name, err)
		}
		if found, valid, matches, err := inspect(index); err != nil || !found || !valid || !matches {
			return fmt.Errorf("index %s did not become valid with the expected definition (valid=%t, matches=%t): %v", index.Name, valid, matches, err)
		}
	}
	for _, retired := range retiredIndexes {
		found, _, matches, err := inspect(retired.Index)
		if err != nil {
			return fmt.Errorf("inspect index %s: %w", retired.Index.Name, err)
		}
		if !found {
			continue
		}
		if !matches {
			return fmt.Errorf("index %s has an incompatible definition; refusing retirement: %w", retired.Index.Name, ErrIndexConflict)
		}
		replacementFound, replacementValid, replacementMatches, err := inspect(retired.Replacement)
		if err != nil {
			return fmt.Errorf("inspect replacement index %s: %w", retired.Replacement.Name, err)
		}
		if !replacementFound || !replacementValid || !replacementMatches {
			return fmt.Errorf("replacement index %s is not valid and compatible; refusing retirement of %s", retired.Replacement.Name, retired.Index.Name)
		}
		if _, err := conn.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+pgx.Identifier{retired.Index.Name}.Sanitize()); err != nil {
			return fmt.Errorf("retire index %s: %w", retired.Index.Name, err)
		}
	}
	// Population commits short batches, so cancellation/restart resumes from the
	// remaining source rows and never holds a write fence across the corpus.
	for {
		result, err := conn.Exec(ctx, `WITH pending AS MATERIALIZED (
 SELECT organization,version_id,generation_id FROM projection_metadata
 WHERE NOT filter_indexed ORDER BY organization,generation_id,version_id
 LIMIT 500 FOR UPDATE SKIP LOCKED)
 UPDATE projection_metadata pm SET data=pm.data FROM pending p
 WHERE (pm.organization,pm.version_id,pm.generation_id)=(p.organization,p.version_id,p.generation_id)`)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			break
		}
	}
	var pending bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS(SELECT FROM projection_metadata WHERE NOT filter_indexed)`).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return ErrIndexBusy
	}
	// All consumers now use point probes or scoped Btree entries. Retiring this
	// installation-wide GIN avoids paying for two complete metadata indexes.
	_, err = conn.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS projection_metadata_values")
	return err
}
