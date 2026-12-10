package postgres

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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
	Unique      bool
	// ExpressionKeys is the complete key list in pg_get_indexdef spelling.
	// Expression indexes compare the full definition, including key options.
	ExpressionKeys string
}

var concurrentIndexes = []indexDefinition{
	{Name: "embedding_files_by_version", Table: "embedding_files", Columns: []string{"organization_id", "version_id", "id"}},
	{Name: "audit_events_by_actor_id", Table: "audit_events", ExpressionKeys: "organization, " + auditActorExpression + ", id"},
	{Name: "parallel_queue_observations_by_age", Table: "parallel_queue_observations", Columns: []string{"dirty_since"}, Predicate: "(revision <> applied_revision)"},
	{Name: "change_events_prune_prefix", Table: "change_events", Columns: []string{"organization", "sequence"}, Include: []string{"occurred_at"}},
	{Name: "change_events_by_corpus", Table: "change_events", Columns: []string{"organization", "corpus_id", "sequence"}},
	{Name: "segments_by_segmentation", Table: "segments", Columns: []string{"organization", "segmentation_id"}},
	// Keep ACL arrays and Segment derivations off btree pages. The hot
	// fence reads those facts through point lookups on the table.
	{Name: "serving_record_versions", Table: "record_versions", Columns: []string{"organization", "id"}, Include: []string{"record_id", "slot", "baseline_ready", "quarantined"}},
	{Name: "serving_segmentations", Table: "segmentations", Columns: []string{"organization", "id"}, Include: []string{"version_id", "segment_count", "lead_segment_id"}},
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
	// Kept distinct from records_catalog_order (organization, corpus_id, id COLLATE "C"):
	// queue_operation_scopes.go and routing_scan.go still page records with default
	// collation (`id>$3 ORDER BY id`), which PostgreSQL cannot satisfy with a
	// COLLATE "C" index when the database default collation is non-C. Retire only
	// after migrating both keyset cursors and queries to COLLATE "C" together with
	// collation-aware replacement inspection.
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
	{Name: "projection_metadata_compact_pending", Table: "projection_metadata", Columns: []string{"organization", "generation_id", "version_id"}, Predicate: "(NOT compact_indexed)"},
	{Name: "projection_metadata_persons_pending", Table: "projection_metadata", Columns: []string{"organization", "generation_id", "version_id"}, Predicate: "(NOT (data @> '{\"_projection\": {\"persons\": true}}'::jsonb))"},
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
	{
		Index:       indexDefinition{Name: "serving_segment_digests", Table: "segments", Columns: []string{"organization", "id"}, Include: []string{"version_id", "segmentation_id", "text_sha256"}},
		Replacement: indexDefinition{Name: "segments_pkey", Table: "segments", Columns: []string{"organization", "id"}, Unique: true},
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
	if err := conn.QueryRow(ctx, `SELECT to_regprocedure('projection_metadata_compact_prune(integer,integer[],integer[],boolean)') IS NOT NULL
 AND to_regprocedure('projection_metadata_legacy_closed()') IS NOT NULL
 AND count(*)=8 FROM pg_trigger
 WHERE tgrelid='projection_metadata'::regclass AND tgenabled='O' AND NOT tgisinternal AND (
  (tgname='projection_metadata_filter_mark' AND tgfoid=to_regprocedure('projection_metadata_filter_mark()') AND tgtype&1=1)
  OR (tgname IN ('projection_metadata_filter_sync','projection_metadata_filter_sync_update') AND tgnewtable IS NOT NULL
      AND tgfoid=to_regprocedure('projection_metadata_filter_sync()') AND tgtype&1=0)
  OR (tgname='projection_metadata_filter_sync_delete' AND tgoldtable IS NOT NULL
      AND tgfoid=to_regprocedure('projection_metadata_filter_sync()') AND tgtype&1=0)
  OR (tgname='projection_metadata_compact_mark' AND tgfoid=to_regprocedure('projection_metadata_compact_mark()') AND tgtype&1=1)
  OR (tgname IN ('projection_metadata_compact_sync','projection_metadata_compact_sync_update') AND tgnewtable IS NOT NULL
      AND tgfoid=to_regprocedure('projection_metadata_compact_sync()') AND tgtype&1=0)
  OR (tgname='projection_metadata_compact_sync_delete' AND tgoldtable IS NOT NULL
      AND tgfoid=to_regprocedure('projection_metadata_compact_sync()') AND tgtype&1=0))`).Scan(&installed); err != nil {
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
	// Drain the old trigger and background-pruner statements before switching
	// both to the same locking protocol. Older binaries still recognize the
	// installed trigger identities and call the database's current functions.
	if _, err = tx.Exec(ctx, `LOCK TABLE projection_metadata,facet_value_prunes IN ACCESS EXCLUSIVE MODE`); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, metadataCatalogSync); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type indexInspection struct {
	found   bool
	valid   bool
	matches bool
}

type indexInspectionSpec struct {
	Ordinal        int      `json:"ord"`
	Name           string   `json:"name"`
	Table          string   `json:"table_name"`
	Columns        []string `json:"columns"`
	Include        []string `json:"include"`
	Predicate      string   `json:"predicate"`
	ExpressionKeys string   `json:"expression_keys"`
	Unique         bool     `json:"is_unique"`
}

const inspectIndexesSQL = `WITH expected AS (
 SELECT ord, name, table_name,
  COALESCE(columns, '{}'::text[]) AS columns,
  COALESCE(include, '{}'::text[]) AS include,
  COALESCE(predicate, '') AS predicate,
  COALESCE(expression_keys, '') AS expression_keys,
  COALESCE(is_unique, false) AS is_unique
 FROM jsonb_to_recordset($2::jsonb) AS e(
  ord int, name text, table_name text, columns text[], include text[],
  predicate text, expression_keys text, is_unique boolean)
)
SELECT e.ord, COALESCE(i.indisvalid, false), CASE
 WHEN i.indexrelid IS NULL THEN false
 ELSE COALESCE(
  i.indrelid=to_regclass(e.table_name) AND am.amname='btree' AND i.indisunique=e.is_unique AND
  CASE WHEN e.expression_keys<>'' THEN pg_get_indexdef(c.oid)=format('CREATE INDEX %I ON %I.%I USING btree (%s)%s%s',
   c.relname, ns.nspname, tab.relname, e.expression_keys,
   CASE WHEN cardinality(e.include)>0 THEN ' INCLUDE (' ||
    (SELECT string_agg(quote_ident(col), ', ' ORDER BY n) FROM unnest(e.include) WITH ORDINALITY AS included(col,n)) || ')' ELSE '' END,
   CASE WHEN e.predicate='' THEN '' ELSE ' WHERE ' || e.predicate END)
  ELSE i.indexprs IS NULL AND i.indnkeyatts=cardinality(e.columns)
  AND NOT EXISTS(SELECT FROM unnest(i.indkey) WITH ORDINALITY k(attnum, ordinal)
                 JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=k.attnum
                 JOIN pg_opclass opc ON opc.oid=i.indclass[k.ordinal::int-1]
                 WHERE i.indcollation[k.ordinal::int-1]<>a.attcollation OR NOT opc.opcdefault)
  AND ARRAY(SELECT a.attname::text FROM unnest(i.indkey) WITH ORDINALITY k(attnum, ordinal)
            JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=k.attnum
            ORDER BY k.ordinal)=(e.columns || e.include)
  AND COALESCE(pg_get_expr(i.indpred, i.indrelid), '')=e.predicate END, false)
 END
FROM pg_class c
JOIN pg_namespace n ON n.oid=c.relnamespace
JOIN expected e ON e.name=c.relname
LEFT JOIN pg_index i ON i.indexrelid=c.oid
LEFT JOIN pg_class tab ON tab.oid=i.indrelid
LEFT JOIN pg_namespace ns ON ns.oid=tab.relnamespace
LEFT JOIN pg_am am ON am.oid=c.relam
WHERE c.relname = ANY($1) AND n.nspname = current_schema()`

func buildIndexInspectionQueryArgs(defs []indexDefinition) ([]string, []byte, error) {
	specs := make([]indexInspectionSpec, len(defs))
	names := make([]string, 0, len(defs))
	seen := make(map[string]struct{}, len(defs))
	for i, def := range defs {
		cols := def.Columns
		if cols == nil {
			cols = []string{}
		}
		inc := def.Include
		if inc == nil {
			inc = []string{}
		}
		specs[i] = indexInspectionSpec{
			Ordinal:        i,
			Name:           def.Name,
			Table:          def.Table,
			Columns:        cols,
			Include:        inc,
			Predicate:      def.Predicate,
			ExpressionKeys: def.ExpressionKeys,
			Unique:         def.Unique,
		}
		if _, ok := seen[def.Name]; !ok {
			seen[def.Name] = struct{}{}
			names = append(names, def.Name)
		}
	}
	payload, err := json.Marshal(specs)
	if err != nil {
		return nil, nil, err
	}
	return names, payload, nil
}

func inspectIndexes(ctx context.Context, conn *pgx.Conn, defs []indexDefinition) ([]indexInspection, error) {
	if len(defs) == 0 {
		return nil, nil
	}
	names, payload, err := buildIndexInspectionQueryArgs(defs)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, inspectIndexesSQL, names, payload)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	results := make([]indexInspection, len(defs))
	for rows.Next() {
		var ord int
		var valid, matches bool
		if err := rows.Scan(&ord, &valid, &matches); err != nil {
			return nil, err
		}
		if ord < 0 || ord >= len(results) {
			return nil, fmt.Errorf("unexpected index inspection ordinal %d", ord)
		}
		results[ord] = indexInspection{found: true, valid: valid, matches: matches}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func inspectIndex(ctx context.Context, conn *pgx.Conn, index indexDefinition) (indexInspection, error) {
	results, err := inspectIndexes(ctx, conn, []indexDefinition{index})
	if err != nil {
		return indexInspection{}, err
	}
	return results[0], nil
}

// Maintenance step timeouts and backfill batch bounds for EnsureIndexes and
// EnsureIndexesWithOptions.
const (
	// DefaultIndexStepTimeout bounds each individual index build, recovery,
	// retirement, VACUUM, or backfill/prune batch instead of enforcing a single
	// monolithic timeout across the entire maintenance pass.
	DefaultIndexStepTimeout = 30 * time.Minute

	// DefaultIndexControlTimeout bounds short metadata, advisory-lock, trigger
	// synchronization, and catalog inspection steps.
	DefaultIndexControlTimeout = 2 * time.Minute

	// DefaultFacetBackfillBatchSize is the number of pending projection_metadata
	// rows updated per short transaction during facet index backfill. At 130M
	// rows this reduces serial transactions from 260,000 (LIMIT 500) to 26,000
	// while keeping each batch lock hold bounded and resumable.
	DefaultFacetBackfillBatchSize = 5000

	// MaxFacetBackfillBatchSize caps configured backfill batches to avoid
	// oversized transition tables and long row-lock holds.
	MaxFacetBackfillBatchSize = 20000
)

// IndexMaintenanceOptions tunes per-step timeouts, facet backfill batching, and
// optional progress reporting for EnsureIndexesWithOptions. Zero values select
// the safe defaults.
type IndexMaintenanceOptions struct {
	// PerIndexTimeout bounds each individual CREATE/DROP INDEX CONCURRENTLY,
	// VACUUM, and backfill/prune batch. Defaults to DefaultIndexStepTimeout.
	PerIndexTimeout time.Duration

	// ControlTimeout bounds session setup, advisory lock acquisition, trigger
	// synchronization, catalog probes, and pending checks. Defaults to
	// DefaultIndexControlTimeout.
	ControlTimeout time.Duration

	// FacetBackfillBatchSize sets the row limit per backfillFacetIndex
	// transaction, clamped to [1, MaxFacetBackfillBatchSize]. Defaults to
	// DefaultFacetBackfillBatchSize.
	FacetBackfillBatchSize int

	// OnProgress, when non-nil, receives structured progress updates after
	// catalog inspection, per-index decisions/builds, and each backfill batch.
	OnProgress func(IndexMaintenanceProgress)
}

// IndexMaintenanceProgress describes a completed or skipped maintenance step.
type IndexMaintenanceProgress struct {
	Phase        string
	Target       string
	Action       string
	RowsAffected int64
	TotalRows    int64
	BatchNumber  int
	BatchSize    int
}

func (o IndexMaintenanceOptions) normalized() IndexMaintenanceOptions {
	if o.PerIndexTimeout <= 0 {
		o.PerIndexTimeout = DefaultIndexStepTimeout
	}
	if o.ControlTimeout <= 0 {
		o.ControlTimeout = DefaultIndexControlTimeout
	}
	if o.FacetBackfillBatchSize <= 0 {
		o.FacetBackfillBatchSize = DefaultFacetBackfillBatchSize
	} else if o.FacetBackfillBatchSize > MaxFacetBackfillBatchSize {
		o.FacetBackfillBatchSize = MaxFacetBackfillBatchSize
	}
	return o
}

func (o IndexMaintenanceOptions) reportProgress(p IndexMaintenanceProgress) {
	if o.OnProgress != nil {
		o.OnProgress(p)
	}
}

func withStepTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, timeout)
}

func formatPGTimeout(d time.Duration) string {
	if d <= 0 {
		return "1ms"
	}
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dmin", d/time.Minute)
	}
	if d >= time.Second && d%time.Second == 0 {
		return fmt.Sprintf("%ds", d/time.Second)
	}
	ms := d.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return fmt.Sprintf("%dms", ms)
}

func sessionTimeoutSQL(perIndexTimeout time.Duration) string {
	return "SET lock_timeout = '0'; SET statement_timeout = '" + formatPGTimeout(perIndexTimeout) + "'"
}

func buildCreateIndexConcurrentlySQL(index indexDefinition) string {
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
	return sql
}

func backfillFacetBatchSQL(marker, assignment string, batchSize int) string {
	return `WITH pending AS MATERIALIZED (
 SELECT organization,version_id,generation_id FROM projection_metadata
 WHERE NOT ` + marker + ` ORDER BY organization,generation_id,version_id
 LIMIT ` + strconv.Itoa(batchSize) + ` FOR UPDATE SKIP LOCKED)
 UPDATE projection_metadata pm SET ` + assignment + ` FROM pending p
 WHERE (pm.organization,pm.version_id,pm.generation_id)=(p.organization,p.version_id,p.generation_id)`
}

type indexMaintenanceBackend interface {
	configureSession(ctx context.Context, perIndexTimeout time.Duration) error
	tryAdvisoryLock(ctx context.Context, lockID int64) (bool, error)
	ensureMetadataCatalogSync(ctx context.Context) error
	legacyFacetsRetired(ctx context.Context) (bool, error)
	inspectIndexes(ctx context.Context, defs []indexDefinition) ([]indexInspection, error)
	execDDL(ctx context.Context, sql string) error
	execBackfillBatch(ctx context.Context, sql string) (int64, error)
	hasPendingBackfill(ctx context.Context, marker string) (bool, error)
	pruneLegacyFacets(ctx context.Context, opts IndexMaintenanceOptions) error
}

type pgIndexMaintenanceBackend struct {
	conn *pgx.Conn
}

func (b pgIndexMaintenanceBackend) configureSession(ctx context.Context, perIndexTimeout time.Duration) error {
	_, err := b.conn.Exec(ctx, sessionTimeoutSQL(perIndexTimeout))
	return err
}

func (b pgIndexMaintenanceBackend) tryAdvisoryLock(ctx context.Context, lockID int64) (bool, error) {
	var locked bool
	err := b.conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", lockID).Scan(&locked)
	return locked, err
}

func (b pgIndexMaintenanceBackend) ensureMetadataCatalogSync(ctx context.Context) error {
	return ensureMetadataCatalogSync(ctx, b.conn)
}

func (b pgIndexMaintenanceBackend) legacyFacetsRetired(ctx context.Context) (bool, error) {
	var retired bool
	err := b.conn.QueryRow(ctx, `SELECT retired FROM facet_legacy_retirement`).Scan(&retired)
	return retired, err
}

func (b pgIndexMaintenanceBackend) inspectIndexes(ctx context.Context, defs []indexDefinition) ([]indexInspection, error) {
	return inspectIndexes(ctx, b.conn, defs)
}

func (b pgIndexMaintenanceBackend) execDDL(ctx context.Context, sql string) error {
	_, err := b.conn.Exec(ctx, sql)
	return err
}

func (b pgIndexMaintenanceBackend) execBackfillBatch(ctx context.Context, sql string) (int64, error) {
	result, err := b.conn.Exec(ctx, sql)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected(), nil
}

func (b pgIndexMaintenanceBackend) hasPendingBackfill(ctx context.Context, marker string) (bool, error) {
	var pending bool
	err := b.conn.QueryRow(ctx, `SELECT EXISTS(SELECT FROM projection_metadata WHERE NOT `+marker+`)`).Scan(&pending)
	return pending, err
}

func (b pgIndexMaintenanceBackend) pruneLegacyFacets(ctx context.Context, opts IndexMaintenanceOptions) error {
	return pruneLegacyFacets(ctx, b.conn, opts)
}

// EnsureIndexes runs resumable index work after schema migrations commit. Each
// build preserves concurrent writes, reuses a matching valid index, repairs
// invalid catalog entries left by canceled builds, and applies an independent
// per-step timeout budget so large tables do not starve later indexes.
func EnsureIndexes(ctx context.Context, pool *pgxpool.Pool) error {
	return EnsureIndexesWithOptions(ctx, pool, IndexMaintenanceOptions{})
}

// EnsureIndexesWithOptions runs EnsureIndexes with caller-provided per-step
// timeout budgets, facet backfill batch sizing, and optional progress callback.
func EnsureIndexesWithOptions(ctx context.Context, pool *pgxpool.Pool, opts IndexMaintenanceOptions) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrIndexSetup, err)
		}
	}()
	opts = opts.normalized()
	acquireCtx, cancelAcquire := withStepTimeout(ctx, opts.ControlTimeout)
	pooled, err := pool.Acquire(acquireCtx)
	cancelAcquire()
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
	return runIndexMaintenance(ctx, pgIndexMaintenanceBackend{conn: conn}, opts)
}

func runIndexMaintenance(ctx context.Context, backend indexMaintenanceBackend, opts IndexMaintenanceOptions) error {
	opts = opts.normalized()

	setupCtx, cancelSetup := withStepTimeout(ctx, opts.ControlTimeout)
	err := backend.configureSession(setupCtx, opts.PerIndexTimeout)
	cancelSetup()
	if err != nil {
		return err
	}

	// Only one live process maintains indexes. Other processes retry promptly
	// instead of waiting on this session for the duration of its index work.
	lockCtx, cancelLock := withStepTimeout(ctx, opts.ControlTimeout)
	locked, err := backend.tryAdvisoryLock(lockCtx, indexAdvisoryLock)
	cancelLock()
	if err != nil {
		return err
	}
	if !locked {
		return ErrIndexBusy
	}

	syncCtx, cancelSync := withStepTimeout(ctx, opts.ControlTimeout)
	err = backend.ensureMetadataCatalogSync(syncCtx)
	cancelSync()
	if err != nil {
		return err
	}

	retireFlagCtx, cancelRetireFlag := withStepTimeout(ctx, opts.ControlTimeout)
	legacyRetired, err := backend.legacyFacetsRetired(retireFlagCtx)
	cancelRetireFlag()
	if err != nil {
		return err
	}

	// Inspect every expected concurrent and retired index in one catalog query
	// before deciding which indexes to build, recover, or retire.
	startupDefs := make([]indexDefinition, 0, len(concurrentIndexes)+len(retiredIndexes))
	startupDefs = append(startupDefs, concurrentIndexes...)
	for _, retired := range retiredIndexes {
		startupDefs = append(startupDefs, retired.Index)
	}
	probeCtx, cancelProbe := withStepTimeout(ctx, opts.ControlTimeout)
	inspected, err := backend.inspectIndexes(probeCtx, startupDefs)
	cancelProbe()
	if err != nil {
		return fmt.Errorf("inspect indexes: %w", err)
	}
	if len(inspected) != len(startupDefs) {
		return fmt.Errorf("inspect indexes: got %d states for %d definitions", len(inspected), len(startupDefs))
	}
	opts.reportProgress(IndexMaintenanceProgress{
		Phase:  "inspect",
		Target: "catalog",
		Action: "probe",
	})

	concurrentInspected := inspected[:len(concurrentIndexes)]
	retiredInspected := inspected[len(concurrentIndexes):]
	for i, index := range concurrentIndexes {
		state := concurrentInspected[i]
		found, valid, matches := state.found, state.valid, state.matches
		if legacyRetired && (index.Table == "projection_metadata_filter_values" || index.Name == "projection_metadata_filter_pending") {
			if found && !matches {
				return fmt.Errorf("index %s has an incompatible definition; refusing retirement: %w", index.Name, ErrIndexConflict)
			}
			if found {
				dropCtx, cancelDrop := withStepTimeout(ctx, opts.PerIndexTimeout)
				err := backend.execDDL(dropCtx, "DROP INDEX CONCURRENTLY IF EXISTS "+pgx.Identifier{index.Name}.Sanitize())
				cancelDrop()
				if err != nil {
					return fmt.Errorf("retire index %s: %w", index.Name, err)
				}
				opts.reportProgress(IndexMaintenanceProgress{
					Phase:  "retire",
					Target: index.Name,
					Action: "retire",
				})
			}
			continue
		}
		if found {
			if !matches {
				return fmt.Errorf("index %s has an incompatible definition; inspect and rename the conflicting object: %w", index.Name, ErrIndexConflict)
			}
			if valid {
				opts.reportProgress(IndexMaintenanceProgress{
					Phase:  "index",
					Target: index.Name,
					Action: "skip_valid",
				})
				continue
			}
			dropCtx, cancelDrop := withStepTimeout(ctx, opts.PerIndexTimeout)
			err := backend.execDDL(dropCtx, "DROP INDEX CONCURRENTLY IF EXISTS "+pgx.Identifier{index.Name}.Sanitize())
			cancelDrop()
			if err != nil {
				return fmt.Errorf("recover index %s: %w", index.Name, err)
			}
			opts.reportProgress(IndexMaintenanceProgress{
				Phase:  "index",
				Target: index.Name,
				Action: "recover_invalid",
			})
		}

		// Each index build gets its own fresh PerIndexTimeout derived from the
		// caller's context so a slow mega-table build never starves later ones.
		buildCtx, cancelBuild := withStepTimeout(ctx, opts.PerIndexTimeout)
		err := backend.execDDL(buildCtx, buildCreateIndexConcurrentlySQL(index))
		cancelBuild()
		if err != nil {
			return fmt.Errorf("build index %s: %w", index.Name, err)
		}

		verifyCtx, cancelVerify := withStepTimeout(ctx, opts.ControlTimeout)
		verifiedRows, err := backend.inspectIndexes(verifyCtx, []indexDefinition{index})
		cancelVerify()
		var verified indexInspection
		if len(verifiedRows) == 1 {
			verified = verifiedRows[0]
		}
		if err != nil {
			return fmt.Errorf("index %s did not become valid with the expected definition (valid=%t, matches=%t): %w", index.Name, verified.valid, verified.matches, err)
		}
		if !verified.found || !verified.valid || !verified.matches {
			return fmt.Errorf("index %s did not become valid with the expected definition (valid=%t, matches=%t): <nil>", index.Name, verified.valid, verified.matches)
		}
		opts.reportProgress(IndexMaintenanceProgress{
			Phase:  "index",
			Target: index.Name,
			Action: "create",
		})
	}
	for i, retired := range retiredIndexes {
		state := retiredInspected[i]
		if !state.found {
			continue
		}
		if !state.matches {
			return fmt.Errorf("index %s has an incompatible definition; refusing retirement: %w", retired.Index.Name, ErrIndexConflict)
		}
		repCtx, cancelRep := withStepTimeout(ctx, opts.ControlTimeout)
		repRows, err := backend.inspectIndexes(repCtx, []indexDefinition{retired.Replacement})
		cancelRep()
		if err != nil {
			return fmt.Errorf("inspect replacement index %s: %w", retired.Replacement.Name, err)
		}
		var replacement indexInspection
		if len(repRows) == 1 {
			replacement = repRows[0]
		}
		if !replacement.found || !replacement.valid || !replacement.matches {
			return fmt.Errorf("replacement index %s is not valid and compatible; refusing retirement of %s", retired.Replacement.Name, retired.Index.Name)
		}
		dropCtx, cancelDrop := withStepTimeout(ctx, opts.PerIndexTimeout)
		err = backend.execDDL(dropCtx, "DROP INDEX CONCURRENTLY IF EXISTS "+pgx.Identifier{retired.Index.Name}.Sanitize())
		cancelDrop()
		if err != nil {
			return fmt.Errorf("retire index %s: %w", retired.Index.Name, err)
		}
		opts.reportProgress(IndexMaintenanceProgress{
			Phase:  "retire",
			Target: retired.Index.Name,
			Action: "retire",
		})
	}
	// Work commits in short batches so a restart only sees remaining sources.
	if !legacyRetired {
		if err := runBackfillFacetIndex(ctx, backend, "filter_indexed", "data=pm.data", opts); err != nil {
			return err
		}
	}
	if err := runBackfillFacetIndex(ctx, backend, "compact_indexed", "compact_indexed=true", opts); err != nil {
		return err
	}
	if legacyRetired {
		// Vacuum can release the empty heap while respecting snapshots that
		// started before retirement and can still see the deleted rows.
		vacCtx, cancelVac := withStepTimeout(ctx, opts.PerIndexTimeout)
		err := backend.execDDL(vacCtx, `VACUUM projection_metadata_filter_values`)
		cancelVac()
		if err != nil {
			return err
		}
	} else if err := backend.pruneLegacyFacets(ctx, opts); err != nil {
		return err
	}
	// All consumers now use point probes or scoped B-tree entries.
	dropLegacyCtx, cancelDropLegacy := withStepTimeout(ctx, opts.PerIndexTimeout)
	err = backend.execDDL(dropLegacyCtx, "DROP INDEX CONCURRENTLY IF EXISTS projection_metadata_values")
	cancelDropLegacy()
	return err
}

func backfillFacetIndex(ctx context.Context, conn *pgx.Conn, marker, assignment string) error {
	return runBackfillFacetIndex(ctx, pgIndexMaintenanceBackend{conn: conn}, marker, assignment, IndexMaintenanceOptions{}.normalized())
}

func runBackfillFacetIndex(ctx context.Context, backend indexMaintenanceBackend, marker, assignment string, opts IndexMaintenanceOptions) error {
	opts = opts.normalized()
	batchSQL := backfillFacetBatchSQL(marker, assignment, opts.FacetBackfillBatchSize)
	var totalRows int64
	var batchNum int
	for {
		batchCtx, cancelBatch := withStepTimeout(ctx, opts.PerIndexTimeout)
		affected, err := backend.execBackfillBatch(batchCtx, batchSQL)
		cancelBatch()
		if err != nil {
			return err
		}
		if affected == 0 {
			break
		}
		batchNum++
		totalRows += affected
		opts.reportProgress(IndexMaintenanceProgress{
			Phase:        "backfill",
			Target:       marker,
			Action:       "batch",
			RowsAffected: affected,
			TotalRows:    totalRows,
			BatchNumber:  batchNum,
			BatchSize:    opts.FacetBackfillBatchSize,
		})
	}
	checkCtx, cancelCheck := withStepTimeout(ctx, opts.ControlTimeout)
	pending, err := backend.hasPendingBackfill(checkCtx, marker)
	cancelCheck()
	if err != nil {
		return err
	}
	if pending {
		return ErrIndexBusy
	}
	opts.reportProgress(IndexMaintenanceProgress{
		Phase:       "backfill",
		Target:      marker,
		Action:      "complete",
		TotalRows:   totalRows,
		BatchNumber: batchNum,
		BatchSize:   opts.FacetBackfillBatchSize,
	})
	return nil
}

func pruneLegacyFacets(ctx context.Context, conn *pgx.Conn, opts IndexMaintenanceOptions) error {
	opts = opts.normalized()
	type scope struct{ org, corpus, generation string }
	listCtx, cancelList := withStepTimeout(ctx, opts.ControlTimeout)
	rows, err := conn.Query(listCtx, `SELECT organization,corpus_id,generation_id FROM facet_scopes WHERE legacy_retired ORDER BY scope_id`)
	if err != nil {
		cancelList()
		return err
	}
	scopes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (scope, error) {
		var s scope
		err := row.Scan(&s.org, &s.corpus, &s.generation)
		return s, err
	})
	cancelList()
	if err != nil {
		return err
	}
	for _, s := range scopes {
		var field, value, version *string
		for {
			// Retired scopes receive no new legacy rows. The keyset avoids
			// repeatedly stepping over deleted entries in a large scope. A
			// restart can begin at the first remaining entry.
			batchCtx, cancelBatch := withStepTimeout(ctx, opts.PerIndexTimeout)
			err := conn.QueryRow(batchCtx, `WITH batch AS MATERIALIZED (
 SELECT ctid,field,value,version_id FROM projection_metadata_filter_values
 WHERE (organization,corpus_id,generation_id)=($1,$2,$3)
 AND ($4::text IS NULL OR (field,value,version_id)>($4,$5::text::jsonb,$6::text))
 ORDER BY field,value,version_id LIMIT 10000 FOR UPDATE SKIP LOCKED
 ), removed AS (
 DELETE FROM projection_metadata_filter_values v USING batch b WHERE v.ctid=b.ctid
 )
 SELECT field,value::text,version_id FROM batch ORDER BY field DESC,value DESC,version_id DESC LIMIT 1`,
				s.org, s.corpus, s.generation, field, value, version).Scan(&field, &value, &version)
			cancelBatch()
			if errors.Is(err, pgx.ErrNoRows) {
				break
			}
			if err != nil {
				return err
			}
		}
		var remaining bool
		checkCtx, cancelCheck := withStepTimeout(ctx, opts.ControlTimeout)
		err := conn.QueryRow(checkCtx, `SELECT EXISTS(SELECT FROM projection_metadata_filter_values
 WHERE (organization,corpus_id,generation_id)=($1,$2,$3))`, s.org, s.corpus, s.generation).Scan(&remaining)
		cancelCheck()
		if err != nil {
			return err
		}
		if remaining {
			return ErrIndexBusy
		}
	}
	return nil
}
