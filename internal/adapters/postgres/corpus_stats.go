package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type CorpusStatsStore struct{ Pool *pgxpool.Pool }

var _ content.CorpusStatsReader = CorpusStatsStore{}

// RecordCount uses the rollup for large unfiltered, unbounded counts once
// bootstrap is complete. Small catalogs still use an exact membership count.
func (s CorpusStatsStore) RecordCount(ctx context.Context, org, id string, q content.RecordQuery) (content.RecordCountResult, error) {
	return s.recordCount(ctx, org, id, q, false)
}

// RecordCountWithCorpusCheck folds the catalog's corpus read into the count
// snapshot when both operations use the same PostgreSQL store.
func (s CorpusStatsStore) RecordCountWithCorpusCheck(ctx context.Context, corpora corpus.Store, org, id string, q content.RecordQuery) (content.RecordCountResult, bool, error) {
	if !sharesCatalogPool(corpora, s.Pool) || database(ctx, s.Pool) != s.Pool {
		return content.RecordCountResult{}, false, nil
	}
	out, err := s.recordCount(ctx, org, id, q, true)
	return out, true, err
}

const recordCountProbeLimit = 10000

func (s CorpusStatsStore) recordCount(ctx context.Context, org, id string, q content.RecordQuery, checkCorpus bool) (out content.RecordCountResult, err error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	args := []any{org, id}
	acl := visibilityPredicate(ctx, &args, "records")
	capped := acl == "" && q.AcceptedAfter == nil && q.AcceptedBefore == nil && len(q.Metadata) == 0
	header, err := statsCorpus(ctx, tx, org, id, capped, checkCorpus)
	if err != nil {
		return out, err
	}
	out = content.RecordCountResult{ObservedAt: header.ObservedAt, Complete: true}
	if capped && header.Complete && header.CatalogTotal > recordCountProbeLimit {
		out.Count, out.Approximate = header.CatalogTotal, true
		return out, tx.Commit(ctx)
	}

	q.CorpusIDs = []string{id}
	// The header already checked archive state in this repeatable-read snapshot.
	where := "records.organization=$1 AND records.corpus_id=$2" + acl + catalogMetadata(q, &args)
	if q.AcceptedAfter != nil || q.AcceptedBefore != nil {
		where += " AND current_accepted_at IS NOT NULL"
	}
	if q.AcceptedAfter != nil {
		args = append(args, catalogBound(*q.AcceptedAfter))
		where += fmt.Sprintf(" AND %s >= $%d", catalogTimeSQL, len(args))
	}
	if q.AcceptedBefore != nil {
		args = append(args, catalogBound(*q.AcceptedBefore))
		where += fmt.Sprintf(" AND %s < $%d", catalogTimeSQL, len(args))
	}
	sql := `SELECT count(*) FROM records WHERE ` + where
	if capped {
		sql = `SELECT count(*) FROM (SELECT 1 FROM records WHERE ` + where + fmt.Sprintf(" LIMIT %d) capped", recordCountProbeLimit+1)
	}

	// statsCorpus already applied the count budget after the header.
	if err = tx.QueryRow(ctx, sql, args...).Scan(&out.Count); err != nil {
		return out, recordCountQueryError(ctx, err)
	}

	if capped && out.Count > recordCountProbeLimit {
		out.Count = header.CatalogTotal
		out.Approximate = true
		out.Complete = header.Complete
	}
	err = tx.Commit(ctx)
	return out, err
}

const statsCorpusFromSQL = ` FROM corpora c LEFT JOIN corpus_record_bootstrap b
 ON (b.organization,b.corpus_id)=(c.organization,c.id)`

const statsCorpusWhereSQL = ` WHERE c.organization=$1 AND c.id=$2`

// recordCountBudgetSQL applies the size budget only to the count statement, on
// the server. A shorter lock budget produces 55P03 instead of disguising
// infrastructure contention as a large window. Connection/network waits retain
// the caller's ctx.
const recordCountBudgetSQL = `SELECT set_config('statement_timeout','2s',true),set_config('lock_timeout','500ms',true)`

// statsCorpus reads the count header and, in the same round trip, sets the
// count budget after the header has run, so the header keeps the session's
// limits. The budget must not share a batch with the count itself: on a cold
// connection pgx parses every queued statement before executing any, and
// PostgreSQL takes the count's table locks at parse time, before lock_timeout.
func statsCorpus(ctx context.Context, tx pgx.Tx, org, id string, rollup, checkCorpus bool) (content.CorpusStats, error) {
	out := content.CorpusStats{CorpusID: id}
	var archived bool
	var config []byte
	sql := `SELECT c.archived,coalesce(b.complete,false),statement_timestamp()`
	targets := []any{&archived, &out.Complete, &out.ObservedAt}
	if rollup {
		sql += `, (SELECT coalesce(sum(catalog),0) FROM corpus_record_totals WHERE organization=$1 AND corpus_id=$2)`
		targets = append(targets, &out.CatalogTotal)
	}
	if checkCorpus {
		sql += "," + effectiveRetrievalSQL
		targets = append(targets, &config)
	}
	sql += statsCorpusFromSQL + statsCorpusWhereSQL
	batch := &pgx.Batch{}
	batch.Queue(sql, org, id)
	batch.Queue(recordCountBudgetSQL)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	if err := results.QueryRow().Scan(targets...); err != nil {
		return out, notFound(err)
	}
	if checkCorpus {
		var cfg corpus.Retrieval
		if err := json.Unmarshal(config, &cfg); err != nil {
			return out, err
		}
	}
	if archived {
		return out, corpus.ErrArchived
	}
	if _, err := results.Exec(); err != nil {
		return out, err
	}
	return out, results.Close()
}

// Classify only the count statement's own server execution timeout. Pool,
// header, commit, lock and connection failures keep their retryable mapping;
// caller cancellation and operator cancellation are not size failures.
func recordCountQueryError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var server *pgconn.PgError
	if errors.As(err, &server) && server.Code == "57014" && server.Message == "canceling statement due to statement timeout" {
		return content.ErrCountTooBroad
	}
	return err
}

// Bootstrap visits one bounded page in one corpus. Canonical writers never
// take this progress lock. Legacy writers observe changes synchronously;
// parallel writers mark Records for the queue reconciler.
// Call only after all canonical writers have been upgraded.
func (s CorpusStatsStore) Bootstrap(ctx context.Context, limit int) (bool, error) {
	if limit < 1 || limit > 1000 {
		return false, content.ErrInvalid
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	_, err = tx.Exec(ctx, `INSERT INTO corpus_record_bootstrap(organization,corpus_id)
 SELECT c.organization,c.id FROM corpora c WHERE NOT EXISTS(SELECT FROM corpus_record_bootstrap b WHERE (b.organization,b.corpus_id)=(c.organization,c.id))
 ORDER BY c.organization,c.id LIMIT 100 ON CONFLICT DO NOTHING`)
	if err != nil {
		return false, err
	}
	var org, id, after string
	err = tx.QueryRow(ctx, `SELECT organization,corpus_id,after_id FROM corpus_record_bootstrap WHERE NOT complete ORDER BY organization,corpus_id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&org, &id, &after)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, tx.Commit(ctx)
	}
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, `SELECT id FROM records WHERE organization=$1 AND corpus_id=$2 AND id>$3 COLLATE "C" ORDER BY id COLLATE "C" LIMIT $4`, org, id, after, limit)
	if err != nil {
		return false, err
	}
	var orgs, ids []string
	for rows.Next() {
		var record string
		if err = rows.Scan(&record); err != nil {
			rows.Close()
			return false, err
		}
		orgs = append(orgs, org)
		ids = append(ids, record)
		after = record
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return false, err
	}
	if len(ids) > 0 {
		batch := &pgx.Batch{}
		queueCorpusRecordObservations(batch, orgs, ids)
		if err = tx.SendBatch(ctx, batch).Close(); err != nil {
			return false, err
		}
	}
	complete := len(ids) < limit
	if _, err = tx.Exec(ctx, `UPDATE corpus_record_bootstrap SET after_id=$3,complete=$4 WHERE organization=$1 AND corpus_id=$2`, org, id, after, complete); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func (s CorpusStatsStore) CorpusStats(ctx context.Context, org, id string, q content.CorpusStatsQuery) (content.CorpusStats, error) {
	if !q.Histogram && !q.Sources {
		// The header and totals need only one statement snapshot.
		return statsHeaderForCaller(ctx, s.Pool, org, id)
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return content.CorpusStats{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	out, err := statsHeaderForCaller(ctx, tx, org, id)
	if err != nil {
		return out, err
	}
	var histSQL, sourceSQL string
	var histArgs, sourceArgs []any
	var h *content.StatsHistogram
	if q.Histogram {
		histSQL, histArgs, h = statsHistogramQuery(ctx, org, id, out, q)
	}
	limit, limitErr := statsSourceLimit(q)
	if q.Sources && limitErr == nil {
		sourceSQL, sourceArgs = statsSourcesQuery(ctx, org, id, q, limit)
	}
	read := func(sql string, args []any) (pgx.Rows, error) { return tx.Query(ctx, sql, args...) }
	var results pgx.BatchResults
	if q.Histogram && q.Sources && limitErr == nil {
		// Both pages depend only on the header, so they share one round trip in
		// the same snapshot. Results are read in queue order, histogram first.
		batch := &pgx.Batch{}
		batch.Queue(histSQL, histArgs...)
		batch.Queue(sourceSQL, sourceArgs...)
		results = tx.SendBatch(ctx, batch)
		// Deferred after Rollback, so it runs first and frees the connection.
		defer results.Close()
		read = func(string, []any) (pgx.Rows, error) { return results.Query() }
	}
	if q.Histogram {
		rows, err := read(histSQL, histArgs)
		if err != nil {
			return out, err
		}
		if err = scanStatsHistogram(rows, h); err != nil {
			return out, err
		}
		out.Histogram = h
	}
	if q.Sources {
		if limitErr != nil {
			return out, limitErr
		}
		rows, err := read(sourceSQL, sourceArgs)
		if err != nil {
			return out, err
		}
		if out.Sources, err = scanStatsSources(rows, limit); err != nil {
			return out, err
		}
	}
	if results != nil {
		if err = results.Close(); err != nil {
			return out, err
		}
	}
	return out, tx.Commit(ctx)
}

func statsHistogramQuery(ctx context.Context, org, id string, out content.CorpusStats, q content.CorpusStatsQuery) (string, []any, *content.StatsHistogram) {
	resolution := 24 * time.Hour
	unit := "day"
	if q.Hourly {
		resolution = time.Hour
		unit = "hour"
	}
	from, to := out.ObservedAt.UTC().Truncate(resolution), out.ObservedAt.UTC().Truncate(resolution)
	if out.FirstCatalogHour != nil {
		from = out.FirstCatalogHour.UTC().Truncate(resolution)
	}
	if out.LastCatalogHour != nil {
		to = out.LastCatalogHour.UTC().Truncate(resolution).Add(resolution)
	}
	if q.From != nil {
		from = q.From.UTC()
	}
	if q.To != nil {
		to = q.To.UTC()
	}
	if q.HistoryAfter != nil {
		from = q.HistoryAfter.UTC()
	}
	// A page covers at most 10,000 consecutive buckets, even when sparse.
	// Grouping never reads outside that interval; the rollup has <=16 rows/hour.
	end := to
	if from.Add(10000 * resolution).Before(end) {
		end = from.Add(10000 * resolution).Truncate(resolution)
	}
	if end.Before(from) {
		end = from
	}
	h := &content.StatsHistogram{From: from, To: end, ResolutionSeconds: int(resolution / time.Second), Items: []content.StatsBucket{}}
	if end.Before(to) {
		next := end
		h.Next = &next
	}
	args := []any{org, id, unit, from, end}
	sql := `SELECT date_trunc($3,hour,'UTC'),sum(eligible),sum(catalog) FROM corpus_record_hours WHERE organization=$1 AND corpus_id=$2 AND hour >= $4 AND hour < $5 GROUP BY 1 ORDER BY 1`
	if acl := visibilityPredicate(ctx, &args, "r"); acl != "" {
		sql = `SELECT date_trunc($3,r.current_accepted_at,'UTC'),count(*) FILTER (WHERE ` + eligibleVersionSQL + `),count(*)` +
			statsRecordsSQL + ` AND r.current_accepted_at >= $4 AND r.current_accepted_at < $5` + acl + ` GROUP BY 1 ORDER BY 1`
	}
	return sql, args, h
}

func scanStatsHistogram(rows pgx.Rows, h *content.StatsHistogram) error {
	defer rows.Close()
	for rows.Next() {
		var b content.StatsBucket
		if err := rows.Scan(&b.Start, &b.Count, &b.CatalogCount); err != nil {
			return err
		}
		h.Items = append(h.Items, b)
	}
	rows.Close()
	return rows.Err()
}

func statsSourceLimit(q content.CorpusStatsQuery) (int, error) {
	limit := q.SourceLimit
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 1000 {
		return limit, content.ErrInvalid
	}
	return limit, nil
}

func statsSourcesQuery(ctx context.Context, org, id string, q content.CorpusStatsQuery, limit int) (string, []any) {
	after := content.SourceStatsKey{}
	if q.SourceAfter != nil {
		after = *q.SourceAfter
	}
	// Select a bounded set of source keys before summing its stripes. OFFSET 0
	// fences the keyset selection from an unbounded hash aggregate plan.
	args := []any{org, id, after.Namespace, after.ConnectorID, limit + 1}
	sql := `SELECT k.namespace,k.connector_id,c.eligible,c.catalog FROM (
   SELECT DISTINCT namespace,connector_id FROM corpus_record_sources WHERE organization=$1 AND corpus_id=$2 AND (namespace,connector_id)>($3 COLLATE "C",$4 COLLATE "C") ORDER BY namespace,connector_id LIMIT $5 OFFSET 0
  ) k CROSS JOIN LATERAL (SELECT sum(eligible) AS eligible,sum(catalog) AS catalog FROM corpus_record_sources s WHERE organization=$1 AND corpus_id=$2 AND s.namespace=k.namespace AND s.connector_id=k.connector_id OFFSET 0) c ORDER BY k.namespace,k.connector_id`
	if acl := visibilityPredicate(ctx, &args, "r"); acl != "" {
		sql = `WITH visible AS (
 SELECT r.namespace,coalesce(a.connector_instance_id,p.connector_instance_id,'unknown') AS connector_id,
  ` + eligibleVersionSQL + ` AS eligible
 FROM records r
 LEFT JOIN record_versions v ON (v.organization,v.id)=(r.organization,r.current_version_id)
 LEFT JOIN accepted_revisions a ON (a.organization,a.record_id,a.slot)=(r.organization,r.id,v.slot)
 LEFT JOIN accepted_revisions p ON v.id IS NULL AND (p.organization,p.version_id)=(r.organization,r.desired_version_id) AND p.accepted_at IS NOT NULL
 WHERE r.organization=$1 AND r.corpus_id=$2` + acl + `
)
SELECT namespace,connector_id,count(*) FILTER (WHERE eligible),count(*) FROM visible
WHERE (namespace COLLATE "C",connector_id COLLATE "C")>($3,$4)
GROUP BY namespace,connector_id ORDER BY namespace COLLATE "C",connector_id COLLATE "C" LIMIT $5`
	}
	return sql, args
}

func scanStatsSources(rows pgx.Rows, limit int) (*content.StatsSources, error) {
	defer rows.Close()
	sources := &content.StatsSources{Items: []content.StatsSource{}}
	for rows.Next() {
		var v content.StatsSource
		if err := rows.Scan(&v.Namespace, &v.ConnectorID, &v.Count, &v.CatalogCount); err != nil {
			return nil, err
		}
		if len(sources.Items) == limit {
			last := sources.Items[limit-1]
			sources.Next = &content.SourceStatsKey{Namespace: last.Namespace, ConnectorID: last.ConnectorID}
			break
		}
		sources.Items = append(sources.Items, v)
	}
	rows.Close()
	return sources, rows.Err()
}

// Enforced aggregates use canonical eligibility and visibility in the same
// repeatable-read snapshot as the caller's histogram and source pages.
const statsRecordsSQL = ` FROM records r LEFT JOIN record_versions v
 ON (v.organization,v.id)=(r.organization,r.current_version_id)
 WHERE r.organization=$1 AND r.corpus_id=$2`

func statsHeaderForCaller(ctx context.Context, db querier, org, id string) (content.CorpusStats, error) {
	args := []any{org, id}
	complete := "coalesce(b.complete,false)"
	// Correlate the aggregates with the header so missing or archived corpora
	// cannot run the canonical membership scan.
	totals := `SELECT coalesce(sum(eligible),0),coalesce(sum(catalog),0),coalesce(sum(undated),0),coalesce(sum(catalog_undated),0),
 (SELECT hour FROM corpus_record_hours WHERE organization=$1 AND corpus_id=$2 ORDER BY hour,shard LIMIT 1),
 (SELECT hour FROM corpus_record_hours WHERE organization=$1 AND corpus_id=$2 ORDER BY hour DESC,shard DESC LIMIT 1)
 FROM corpus_record_totals WHERE organization=$1 AND corpus_id=$2 AND NOT c.archived`
	if acl := visibilityPredicate(ctx, &args, "r"); acl != "" {
		complete = "true"
		totals = `SELECT count(*) FILTER (WHERE ` + eligibleVersionSQL + `),count(*),
 count(*) FILTER (WHERE r.current_accepted_at IS NULL AND ` + eligibleVersionSQL + `),
 count(*) FILTER (WHERE r.current_accepted_at IS NULL),
 date_trunc('hour',min(r.current_accepted_at),'UTC'),date_trunc('hour',max(r.current_accepted_at),'UTC')` +
			statsRecordsSQL + acl + ` AND NOT c.archived`
	}
	sql := "SELECT c.archived," + complete + ",statement_timestamp(),totals.*" +
		statsCorpusFromSQL + " CROSS JOIN LATERAL (" + totals + ") totals" + statsCorpusWhereSQL
	out := content.CorpusStats{CorpusID: id}
	var archived bool
	err := db.QueryRow(ctx, sql, args...).Scan(&archived, &out.Complete, &out.ObservedAt,
		&out.Total, &out.CatalogTotal, &out.UndatedTotal, &out.CatalogUndatedTotal, &out.FirstCatalogHour, &out.LastCatalogHour)
	if err != nil {
		return content.CorpusStats{}, notFound(err)
	}
	if archived {
		return content.CorpusStats{}, corpus.ErrArchived
	}
	out.Approximate = !out.Complete
	return out, nil
}

func sharesCatalogPool(corpora corpus.Store, pool *pgxpool.Pool) bool {
	switch store := corpora.(type) {
	case Store:
		return store.Pool == pool
	case *Store:
		return store != nil && store.Pool == pool
	default:
		return false
	}
}

func (s Store) ReadCatalogCorpora(ctx context.Context, org string, ids []string) (map[string]content.CatalogCorpus, error) {
	return readCatalogCorpora(ctx, database(ctx, s.Pool), org, ids, false)
}

// ReadRoutedCatalogCorpora resolves the catalog's filter mapping and Corpus
// state together when the catalog and routing share a PostgreSQL pool.
func (s ProjectionStore) ReadRoutedCatalogCorpora(ctx context.Context, corpora corpus.Store, org string, ids []string) (map[string]content.CatalogCorpus, error) {
	if !sharesCatalogPool(corpora, s.Pool) {
		return nil, nil
	}
	return readCatalogCorpora(ctx, database(ctx, s.Pool), org, ids, true)
}

func readCatalogCorpora(ctx context.Context, db querier, org string, ids []string, routed bool) (map[string]content.CatalogCorpus, error) {
	// PostgreSQL rejects a whole text array containing an unencodable ID.
	// Fall back to ordered reads so an earlier Corpus error still wins.
	for _, id := range ids {
		if !utf8.ValidString(id) || strings.IndexByte(id, 0) >= 0 {
			return nil, nil
		}
	}
	// Unfiltered listings only need the Corpus state and the effective
	// retrieval configuration checked by Store.Read.
	sql := `SELECT c.id,c.archived,` + effectiveRetrievalSQL + ` FROM corpora c`
	if routed {
		sql = `SELECT c.id,c.archived,COALESCE(g.retrieval,c.retrieval),
 g.id,COALESCE(g.metadata_projected,false),g.spaces,g.ingestion_routing,
 COALESCE(g.collection,''),COALESCE(g.source_namespace_projected,false),
 COALESCE(g.item_keywords_projected,false),COALESCE(g.modality_projected,false),COALESCE(g.persons_projected,false),
 COALESCE(g.space_id,''),COALESCE(g.profile_version,''),COALESCE(g.spaces_projected,false)
 FROM corpora c LEFT JOIN ` + effectiveGenerationsSQL + ` g ON g.id=` + routedGenerationSQL("c.organization", "c.id")
	}
	rows, err := db.Query(ctx, sql+` WHERE c.organization=$1 AND c.id=ANY($2::text[])`, org, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]content.CatalogCorpus, len(ids))
	for rows.Next() {
		var id string
		var activeGeneration *string
		var archived bool
		var generation generationRow
		targets := []any{&id, &archived, &generation.cfg}
		if routed {
			targets = append(targets, &activeGeneration, &generation.g.MetadataProjected, &generation.spaces, &generation.routing,
				&generation.g.Collection, &generation.g.SourceNamespaceProjected, &generation.g.ItemKeywordsProjected, &generation.g.ModalityProjected, &generation.g.PersonsProjected,
				&generation.g.SpaceID, &generation.g.ProfileVersion, &generation.g.SpacesProjected)
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		var cfg corpus.Retrieval
		row := content.CatalogCorpus{Err: json.Unmarshal(generation.cfg, &cfg)}
		switch {
		case row.Err != nil:
		case archived:
			row.Err = corpus.ErrArchived
		case !routed:
		case activeGeneration == nil:
			row.GenerationErr = pgx.ErrNoRows
		default:
			generation.g.ID = *activeGeneration
			row.Generation, row.GenerationErr = generation.decode()
		}
		result[id] = row
	}
	return result, rows.Err()
}
