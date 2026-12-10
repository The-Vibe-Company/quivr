package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// These are installation-independent work bounds, not usage entitlements.
const metadataCandidateLimit = 10000
const metadataOrderedLimit = 16384
const metadataReadBudget = 250 * time.Millisecond
const catalogColumns = `id,corpus_id,namespace,record_key,withdrawn,coalesce(current_version_id,'') AS current_version_id,current_accepted_at`

func (s RecordStore) metadataRecords(parent context.Context, org, corpusID string, q content.RecordQuery) (result []content.Record, err error) {
	// Pool pressure and connection failures are transient, independent of filter
	// selectivity. Bound acquisition separately and leave its error retryable.
	acquire, stopAcquire := context.WithTimeout(parent, metadataReadBudget)
	var tx pgx.Tx
	db := database(parent, s.Pool)
	pool, _ := db.(*pgxpool.Pool)
	if pool != nil {
		tx, err = s.Pool.BeginTx(acquire, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	} else {
		tx, err = db.Begin(acquire)
	}
	stopAcquire()
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
		defer stop()
		_ = tx.Rollback(cleanup)
	}()
	q.CorpusIDs = union(q.CorpusIDs, nil)
	if len(q.CorpusIDs) == 0 {
		q.CorpusIDs = []string{corpusID}
	}
	ctx, cancel := context.WithTimeout(parent, metadataReadBudget)
	defer cancel()
	defer func() {
		if err == nil {
			return
		}
		if parent.Err() != nil {
			err = parent.Err()
			return
		}
		var sqlError *pgconn.PgError
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &sqlError) && sqlError.Code == "57014" && sqlError.Message == "canceling statement due to statement timeout") {
			err = publicerr.FilterTooBroad
		}
	}()
	// pgx may prepare a cold batch before executing its queued timeout.
	// Start with a server guard for preparation as well as execution.
	timeout, err := metadataTimeout(ctx)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, metadataTimeoutSQL, timeout); err != nil {
		return nil, err
	}
	if corpus.FiltersPersons(q.Metadata) {
		if err = requireCatalogPersons(ctx, tx, org, q.FilterRoutes); err != nil {
			return nil, err
		}
	}
	if q.Modality != "" && len(q.CorpusIDs) > 1 {
		// Skip empty modality corpora in the same snapshot and read budget.
		q.CorpusIDs, err = metadataModalCorpora(ctx, tx, org, q)
		if err != nil {
			return nil, err
		}
	}
	result = []content.Record{}
	seen := map[string]bool{}
	for _, id := range q.CorpusIDs {
		for _, route := range q.FilterRoutes {
			if route.CorpusID != id {
				continue
			}
			single := q
			single.CorpusIDs = []string{id}
			single.FilterRoutes = []content.CatalogFilterRoute{route}
			page, e := metadataCorpusPage(ctx, tx, pool, org, id, single, route)
			if e != nil {
				return nil, e
			}
			for _, r := range page {
				if !seen[r.ID] {
					result = append(result, r)
					seen[r.ID] = true
				}
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		a, b := result[i], result[j]
		if q.Order == content.AcceptedAtDesc {
			if a.CurrentAcceptedAt == nil && b.CurrentAcceptedAt != nil {
				return false
			}
			if b.CurrentAcceptedAt == nil && a.CurrentAcceptedAt != nil {
				return true
			}
			if a.CurrentAcceptedAt != nil && !a.CurrentAcceptedAt.Equal(*b.CurrentAcceptedAt) {
				return a.CurrentAcceptedAt.After(*b.CurrentAcceptedAt)
			}
			return a.ID > b.ID
		}
		return a.ID < b.ID
	})
	if len(result) > q.Limit {
		result = result[:q.Limit]
	}
	return result, nil
}

func metadataModalCorpora(ctx context.Context, tx pgx.Tx, org string, q content.RecordQuery) (_ []string, err error) {
	routes := make([]string, 0, len(q.FilterRoutes))
	for _, route := range q.FilterRoutes {
		if slices.Contains(q.CorpusIDs, route.CorpusID) {
			routes = append(routes, route.CorpusID)
		}
	}
	args := []any{org, routes}
	q.Metadata = nil
	where := "records.organization=$1 AND records.corpus_id=requested.corpus_id" +
		catalogPredicates(q, &args, "requested.corpus_id")
	cursor, order := catalogCursor(q, &args)
	where += cursor + visibilityPredicate(ctx, &args, "records")
	page := catalogWindow("id,current_accepted_at", where, order, "1", q.Modality)
	results, err := metadataStatement(ctx, tx, `SELECT requested.corpus_id FROM unnest($2::text[]) AS requested(corpus_id)
 CROSS JOIN LATERAL (`+page+`) candidate`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, results.Close()) }()
	rows, err := results.Query()
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

const metadataTimeoutSQL = `SELECT set_config('statement_timeout',$1,true)`
const dateEpochReadySQL = `SELECT to_regprocedure('projection_metadata_filter_epoch(text)') IS NOT NULL`
const dateEpochCacheLimit = 1024

// Positive readiness of projection_metadata_filter_epoch(text) is immutable
// once migrations or index bootstrap install it; false is never cached so
// newly applied migrations take effect immediately without a restart.
var dateEpochReadiness = struct {
	sync.RWMutex
	ready map[*pgxpool.Pool]struct{}
}{ready: make(map[*pgxpool.Pool]struct{})}

func dateEpochReadyCached(pool *pgxpool.Pool) bool {
	if pool == nil {
		return false
	}
	dateEpochReadiness.RLock()
	_, ok := dateEpochReadiness.ready[pool]
	dateEpochReadiness.RUnlock()
	return ok
}

func rememberDateEpochReady(pool *pgxpool.Pool) {
	if pool == nil {
		return
	}
	dateEpochReadiness.Lock()
	if len(dateEpochReadiness.ready) >= dateEpochCacheLimit {
		clear(dateEpochReadiness.ready)
	}
	dateEpochReadiness.ready[pool] = struct{}{}
	dateEpochReadiness.Unlock()
}

func metadataTimeout(ctx context.Context) (string, error) {
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return "", publicerr.FilterTooBroad
	}
	return fmt.Sprint(max(1, remaining.Milliseconds())), nil
}

// Every statement gets only the time left on the shared data-read deadline.
// Earlier windows and probes consume the same budget as the final page.
func metadataStatement(ctx context.Context, tx pgx.Tx, sql string, args ...any) (pgx.BatchResults, error) {
	timeout, err := metadataTimeout(ctx)
	if err != nil {
		return nil, err
	}
	// Queue setup with the read so each window gets its remaining server
	// budget without waiting for a separate set_config response.
	batch := &pgx.Batch{}
	batch.Queue(metadataTimeoutSQL, timeout)
	batch.Queue(sql, args...)
	results := tx.SendBatch(ctx, batch)
	if _, err := results.Exec(); err != nil {
		_ = results.Close()
		return nil, err
	}
	return results, nil
}

func metadataScan(ctx context.Context, tx pgx.Tx, sql string, args []any, dest ...any) error {
	results, err := metadataStatement(ctx, tx, sql, args...)
	if err != nil {
		return err
	}
	err = results.QueryRow().Scan(dest...)
	return errors.Join(err, results.Close())
}

func metadataScanPair(ctx context.Context, tx pgx.Tx, sql1 string, args1, dest1 []any, sql2 string, args2, dest2 []any) error {
	timeout, err := metadataTimeout(ctx)
	if err != nil {
		return err
	}
	batch := &pgx.Batch{}
	batch.Queue(metadataTimeoutSQL, timeout)
	batch.Queue(sql1, args1...)
	batch.Queue(sql2, args2...)
	results := tx.SendBatch(ctx, batch)
	if _, err := results.Exec(); err != nil {
		_ = results.Close()
		return err
	}
	if err := results.QueryRow().Scan(dest1...); err != nil {
		return errors.Join(err, results.Close())
	}
	err = results.QueryRow().Scan(dest2...)
	return errors.Join(err, results.Close())
}

func metadataCorpusPage(ctx context.Context, tx pgx.Tx, pool *pgxpool.Pool, org, id string, q content.RecordQuery, route content.CatalogFilterRoute) ([]content.Record, error) {
	store := legacyPostings
	hasDateFilter := false
	for _, f := range route.Filters {
		if f.Gte != "" || f.Lte != "" {
			hasDateFilter = true
			break
		}
	}
	needDateProbe := hasDateFilter && !dateEpochReadyCached(pool)
	if len(route.Filters) > 0 {
		var datesReady bool
		ready, retired, err := facetPostingStatus(org, q.FilterRoutes, func(sql string, args []any, dest ...any) error {
			if !needDateProbe {
				return metadataScan(ctx, tx, sql, args, dest...)
			}
			return metadataScanPair(ctx, tx, sql, args, dest, dateEpochReadySQL, nil, []any{&datesReady})
		})
		if err != nil {
			return nil, err
		}
		if needDateProbe {
			if !datesReady {
				return nil, publicerr.ContentUnavailable
			}
			rememberDateEpochReady(pool)
		}
		if ready {
			store = compactPostings
		} else if retired {
			store = projectionJSON
		}
	}
	page, last, complete, err := metadataOrderedWindow(ctx, tx, org, id, q, 512, store)
	if err != nil || complete {
		return page, err
	}
	if len(route.Filters) > 0 && store != projectionJSON {
		ready := store == compactPostings
		if !ready {
			ready, err = checkFilterValuesReady(pool, org, q.FilterRoutes, func(sql string, args []any, dest ...any) error {
				return metadataScan(ctx, tx, sql, args, dest...)
			})
			if err != nil {
				return nil, err
			}
		}
		if ready {
			for _, filter := range route.Filters {
				var versions []string
				var complete bool
				var err error
				if store == compactPostings {
					versions, complete, err = compactMetadataAnchor(ctx, tx, org, id, route.GenerationID, filter)
				} else {
					versions, complete, err = metadataAnchor(ctx, tx, org, id, route.GenerationID, filter)
				}
				if err != nil {
					return nil, err
				}
				if complete {
					return metadataCandidatePage(ctx, tx, org, id, q, versions, store)
				}
			}
		}
	}
	scanned := 512
	for size := 1024; scanned < metadataOrderedLimit; size *= 2 {
		window := q
		window.AfterID = last.ID
		window.AfterVersionID = ""
		window.AfterAcceptedAt = last.CurrentAcceptedAt
		window.Limit = q.Limit - len(page)
		count := min(size, metadataOrderedLimit-scanned)
		more, end, done, e := metadataOrderedWindow(ctx, tx, org, id, window, count, store)
		if e != nil {
			return nil, e
		}
		page = append(page, more...)
		last = end
		scanned += count
		if done {
			return page, nil
		}
	}
	return nil, publicerr.FilterTooBroad
}

func metadataOrderedWindow(ctx context.Context, tx pgx.Tx, org, id string, q content.RecordQuery, size int, store facetPostingStore) (page []content.Record, last content.Record, complete bool, err error) {
	args := []any{org, id}
	unfiltered := q
	unfiltered.Metadata = nil
	where := catalogRange(unfiltered, &args)
	cursor, order := catalogCursor(q, &args)
	where += cursor + visibilityPredicate(ctx, &args, "records")
	args = append(args, size)
	limit := fmt.Sprintf("$%d", len(args))
	matched := metadataCatalogPredicate(q, &args, store)
	window := catalogWindow("organization,"+catalogColumns, where, order, limit, q.Modality)
	sql := `WITH records AS MATERIALIZED (` + window + `)
 SELECT ` + catalogColumns + `, (true` + matched + `) AS matched FROM records ORDER BY ` + order
	results, err := metadataStatement(ctx, tx, sql, args...)
	if err != nil {
		return
	}
	defer func() { err = errors.Join(err, results.Close()) }()
	rows, e := results.Query()
	if e != nil {
		err = e
		return
	}
	defer rows.Close()
	page = []content.Record{}
	count := 0
	for rows.Next() {
		var r content.Record
		var matches bool
		if err = rows.Scan(&r.ID, &r.Source.CorpusID, &r.Source.Namespace, &r.Source.RecordKey, &r.Withdrawn, &r.CurrentVersionID, &r.CurrentAcceptedAt, &matches); err != nil {
			return
		}
		last = r
		count++
		if matches && len(page) < q.Limit {
			page = append(page, r)
		}
	}
	err = rows.Err()
	complete = count < size || len(page) >= q.Limit
	return
}

func metadataCatalogPredicate(q content.RecordQuery, args *[]any, store facetPostingStore) string {
	if store != compactPostings {
		return catalogMetadataDates(q, args, store == legacyPostings)
	}
	if len(q.Metadata) == 0 {
		return ""
	}
	bind := func(v any) string { *args = append(*args, v); return fmt.Sprintf("$%d", len(*args)) }
	route := q.FilterRoutes[0]
	where := []string{
		"(s.organization,s.corpus_id,s.generation_id)=(records.organization,records.corpus_id," + bind(route.GenerationID) + ")",
		"fv.version_id=records.current_version_id",
	}
	for _, f := range route.Filters {
		where = append(where, compactVersionFilter(f, "fv", bind))
	}
	return " AND EXISTS(SELECT 1 FROM facet_scopes s JOIN facet_versions fv USING (scope_id) WHERE " +
		strings.Join(where, " AND ") + " OFFSET 0)"
}

func compactMetadataAnchor(ctx context.Context, tx pgx.Tx, org, id, generation string, f corpus.TypedFilter) (_ []string, _ bool, err error) {
	if len(f.AnyOf) == 0 && f.Gte == "" && f.Lte == "" {
		return nil, false, nil
	}
	args := []any{org, id, generation}
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	// Limit the narrow postings before decoding IDs. A broad anchor consumes
	// at most the overflow sentinel, without sorting or scanning other scopes.
	sql := `WITH candidates AS MATERIALIZED (
 SELECT p.scope_id,p.version_int` + compactFilterFrom + `
 WHERE p.scope_id=(SELECT scope_id FROM facet_scopes WHERE (organization,corpus_id,generation_id)=($1,$2,$3)) AND ` +
		compactFilterValues(f, bind) + ` LIMIT ` + bind(metadataCandidateLimit+1) + `
 ) SELECT v.version_id FROM candidates JOIN facet_versions v USING (scope_id,version_int)`
	results, err := metadataStatement(ctx, tx, sql, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { err = errors.Join(err, results.Close()) }()
	rows, err := results.Query()
	if err != nil {
		return nil, false, err
	}
	versions, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(versions) > metadataCandidateLimit {
		return nil, false, err
	}
	return union(versions, nil), true, nil
}

func metadataAnchor(ctx context.Context, tx pgx.Tx, org, id, generation string, f corpus.TypedFilter) ([]string, bool, error) {
	needles := f.AnyOf
	ranged := len(needles) == 0 && (f.Gte != "" || f.Lte != "")
	if ranged {
		needles = []any{nil}
	}
	all := []string{}
	queried := map[string]bool{}
	for _, needle := range needles {
		raw, err := json.Marshal(needle)
		if err != nil {
			return nil, false, err
		}
		if !ranged && queried[string(raw)] {
			continue
		}
		queried[string(raw)] = true
		lastVersion := ""
		var lastDate int64
		for {
			args := []any{org, id, generation, f.Field}
			bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
			where := `organization=$1 AND corpus_id=$2 AND generation_id=$3 AND field=$4`
			order, dateColumn := "version_id", "NULL::bigint"
			if f.Gte != "" || f.Lte != "" {
				where += " AND date_epoch_ms IS NOT NULL"
				if f.Gte != "" {
					where += " AND date_epoch_ms >= projection_metadata_filter_epoch(" + bind(f.Gte) + ")"
				}
				if f.Lte != "" {
					where += " AND date_epoch_ms <= projection_metadata_filter_epoch(" + bind(f.Lte) + ")"
				}
			}
			if ranged {
				order, dateColumn = "date_epoch_ms,version_id", "date_epoch_ms"
				if lastVersion != "" {
					where += " AND (date_epoch_ms,version_id) > (" + bind(lastDate) + "," + bind(lastVersion) + ")"
				}
			} else {
				where += " AND value=" + bind(raw) + "::jsonb"
				if lastVersion != "" {
					where += " AND version_id > " + bind(lastVersion)
				}
			}
			// Small keyset windows make ordered index startup cheap even when field
			// statistics underestimate a common value. An eager bitmap/sort over the
			// complete anchor must not be needed to find its overflow sentinel.
			size := min(512, metadataCandidateLimit+1-len(all))
			sql := `SELECT version_id,` + dateColumn + ` FROM projection_metadata_filter_values WHERE ` + where + ` ORDER BY ` + order + ` LIMIT ` + bind(size)
			results, err := metadataStatement(ctx, tx, sql, args...)
			if err != nil {
				return nil, false, err
			}
			rows, err := results.Query()
			if err != nil {
				return nil, false, errors.Join(err, results.Close())
			}
			var version string
			var date *int64
			tag, err := pgx.ForEachRow(rows, []any{&version, &date}, func() error {
				all = append(all, version)
				lastVersion = version
				if date != nil {
					lastDate = *date
				}
				return nil
			})
			if err = errors.Join(err, results.Close()); err != nil {
				return nil, false, err
			}
			if len(all) > metadataCandidateLimit {
				return nil, false, nil
			}
			if tag.RowsAffected() < int64(size) {
				break
			}
		}
	}
	return union(all, nil), true, nil
}

func metadataCandidatePage(ctx context.Context, tx pgx.Tx, org, id string, q content.RecordQuery, versions []string, store facetPostingStore) (_ []content.Record, err error) {
	if len(versions) == 0 {
		return []content.Record{}, nil
	}
	args := []any{org, id, versions}
	unfiltered := q
	unfiltered.Metadata = nil
	where := catalogRange(unfiltered, &args) + metadataCatalogPredicate(q, &args, store) + catalogModality(q.Modality, false)
	cursor, order := catalogCursor(q, &args)
	where += cursor + visibilityPredicate(ctx, &args, "records")
	args = append(args, q.Limit)
	// The lateral limit keeps lookup work proportional to the bounded anchor,
	// even when a planner would otherwise prefer the catalog's ordered walk.
	sql := `WITH candidates AS MATERIALIZED (SELECT unnest($3::text[]) AS version_id)
 SELECT records.* FROM candidates CROSS JOIN LATERAL (
 SELECT ` + catalogColumns + ` FROM records WHERE ` + where + ` AND current_version_id=candidates.version_id LIMIT 1
 ) records ORDER BY ` + order + fmt.Sprintf(" LIMIT $%d", len(args))
	results, err := metadataStatement(ctx, tx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, results.Close()) }()
	rows, err := results.Query()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := []content.Record{}
	for rows.Next() {
		var r content.Record
		if err = rows.Scan(&r.ID, &r.Source.CorpusID, &r.Source.Namespace, &r.Source.RecordKey, &r.Withdrawn, &r.CurrentVersionID, &r.CurrentAcceptedAt); err != nil {
			return nil, err
		}
		page = append(page, r)
	}
	return page, rows.Err()
}
