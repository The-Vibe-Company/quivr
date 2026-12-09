package postgres

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/observability"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ObservabilityStore keeps the observability rollups (THE-795).
type ObservabilityStore struct{ Pool *pgxpool.Pool }

var _ observability.Store = ObservabilityStore{}

// maxRollupRows bounds one read; the tiers keep a window near a hundred
// buckets per key, so it is only a guard.
const maxRollupRows = 20000

// upsertRollupsSQL adds every input row to its stored bucket in one
// statement. Inputs are distinct primary keys and insert in primary-key order,
// so concurrent flushes of the api and the worker lock rows in the same order.
// Buckets arrive flattened, $13 per row. The later error wins; a tie goes to
// the incoming row.
const upsertRollupsSQL = `INSERT INTO observability_rollups AS r
  (organization,series,resolution_s,bucket_start,key,count,errors,items_sum,over_objective,duration_sum_ms,buckets,last_error_code,last_error_at)
SELECT i.organization,i.series,i.resolution_s,i.bucket_start,i.key,i.count,i.errors,i.items_sum,i.over_objective,i.duration_sum_ms,
  ($11::bigint[])[(i.n::int-1)*$13::int+1:i.n::int*$13::int],i.last_error_code,i.last_error_at
FROM unnest($1::text[],$2::text[],$3::int[],$4::timestamptz[],$5::text[],$6::bigint[],$7::bigint[],$8::bigint[],$9::bigint[],$10::float8[],$12::text[],$14::timestamptz[])
  WITH ORDINALITY i(organization,series,resolution_s,bucket_start,key,count,errors,items_sum,over_objective,duration_sum_ms,last_error_code,last_error_at,n)
ORDER BY i.organization,i.series,i.resolution_s,i.bucket_start,i.key
ON CONFLICT (organization,series,resolution_s,bucket_start,key) DO UPDATE SET
  count=r.count+excluded.count,
  errors=r.errors+excluded.errors,
  items_sum=r.items_sum+excluded.items_sum,
  over_objective=r.over_objective+excluded.over_objective,
  duration_sum_ms=r.duration_sum_ms+excluded.duration_sum_ms,
  buckets=ARRAY(SELECT coalesce(a,0)+coalesce(b,0) FROM unnest(r.buckets,excluded.buckets) WITH ORDINALITY AS t(a,b,i) ORDER BY i),
  last_error_code=CASE WHEN excluded.last_error_at IS NOT NULL AND (r.last_error_at IS NULL OR excluded.last_error_at>=r.last_error_at)
    THEN excluded.last_error_code ELSE r.last_error_code END,
  last_error_at=greatest(r.last_error_at,excluded.last_error_at)`

// UpsertRollups adds every row to its stored bucket in one statement. Rows sharing a primary key merge first, in input order, as
// sequential upserts would: sums and buckets add, and the later error wins.
func (s ObservabilityStore) UpsertRollups(ctx context.Context, rows []observability.Row) error {
	if len(rows) == 0 {
		return nil
	}
	type id struct {
		org, series, key string
		resolution       time.Duration
		start            int64
	}
	merged := make([]observability.Row, 0, len(rows))
	index := make(map[id]int, len(rows))
	for _, r := range rows {
		k := id{r.Organization, r.Series, r.Key, r.Resolution, r.Start.UnixNano()}
		at, ok := index[k]
		if !ok {
			index[k] = len(merged)
			merged = append(merged, r)
			continue
		}
		m := &merged[at]
		m.Count += r.Count
		m.Errors += r.Errors
		m.Items += r.Items
		m.OverObjective += r.OverObjective
		m.DurationSumMS += r.DurationSumMS
		for b := range m.Buckets {
			m.Buckets[b] += r.Buckets[b]
		}
		if !r.LastErrorAt.IsZero() && (m.LastErrorAt.IsZero() || !r.LastErrorAt.Before(m.LastErrorAt)) {
			m.LastErrorCode, m.LastErrorAt = r.LastErrorCode, r.LastErrorAt
		}
	}
	n := len(merged)
	orgs, series, keys, codes := make([]string, n), make([]string, n), make([]string, n), make([]*string, n)
	resolutions := make([]int32, n)
	starts, ats := make([]time.Time, n), make([]*time.Time, n)
	counts, errs, items, over := make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n)
	durations := make([]float64, n)
	buckets := make([]int64, 0, n*observability.Buckets)
	for i := range merged {
		r := &merged[i]
		orgs[i], series[i], keys[i] = r.Organization, r.Series, r.Key
		resolutions[i], starts[i] = int32(r.Resolution/time.Second), r.Start
		counts[i], errs[i], items[i], over[i], durations[i] = r.Count, r.Errors, r.Items, r.OverObjective, r.DurationSumMS
		buckets = append(buckets, r.Buckets[:]...)
		if !r.LastErrorAt.IsZero() {
			codes[i], ats[i] = &r.LastErrorCode, &r.LastErrorAt
		}
	}
	// A single statement is atomic: no explicit transaction is needed.
	_, err := s.Pool.Exec(ctx, upsertRollupsSQL, orgs, series, resolutions, starts, keys, counts, errs, items, over, durations, buckets, codes, observability.Buckets, ats)
	return err
}

// PruneRollups deletes the rows of one resolution that start before before.
func (s ObservabilityStore) PruneRollups(ctx context.Context, resolution time.Duration, before time.Time) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM observability_rollups WHERE resolution_s=$1 AND bucket_start<$2`, int(resolution/time.Second), before)
	return tag.RowsAffected(), err
}

// ReadRollups lists one Organization's rows of a series and resolution from
// from on, by key then bucket; only those of keys when any are given.
func (s ObservabilityStore) ReadRollups(ctx context.Context, org, series string, resolution time.Duration, from time.Time, keys ...string) ([]observability.Row, error) {
	var only []string
	if len(keys) > 0 {
		only = keys
	}
	rows, err := s.Pool.Query(ctx, `SELECT key,bucket_start,count,errors,items_sum,over_objective,duration_sum_ms,buckets,coalesce(last_error_code,''),last_error_at
FROM observability_rollups WHERE organization=$1 AND series=$2 AND resolution_s=$3 AND bucket_start>=$4 AND ($6::text[] IS NULL OR key=ANY($6))
ORDER BY key,bucket_start LIMIT $5`, org, series, int(resolution/time.Second), from, maxRollupRows, only)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []observability.Row{}
	for rows.Next() {
		r := observability.Row{Organization: org, Series: series, Resolution: resolution}
		var buckets []int64
		var at *time.Time
		if err := rows.Scan(&r.Key, &r.Start, &r.Count, &r.Errors, &r.Items, &r.OverObjective, &r.DurationSumMS, &buckets, &r.LastErrorCode, &at); err != nil {
			return nil, err
		}
		copy(r.Buckets[:], buckets)
		if at != nil {
			r.LastErrorAt = at.UTC()
		}
		r.Start = r.Start.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// TopKeys sums one series per key over the rows from from on, largest
// first. The window functions run before LIMIT, so the total and the number
// of keys cover every key.
func (s ObservabilityStore) TopKeys(ctx context.Context, org, series string, resolution time.Duration, from time.Time, limit int) (observability.Ranking, error) {
	rows, err := s.Pool.Query(ctx, `SELECT key,sum(count)::bigint,(sum(sum(count)) OVER ())::bigint,count(*) OVER () FROM observability_rollups
WHERE organization=$1 AND series=$2 AND resolution_s=$3 AND bucket_start>=$4
GROUP BY key ORDER BY sum(count) DESC,key LIMIT $5`, org, series, int(resolution/time.Second), from, limit)
	if err != nil {
		return observability.Ranking{}, err
	}
	defer rows.Close()
	out := observability.Ranking{Keys: []observability.KeyCount{}}
	for rows.Next() {
		var k observability.KeyCount
		if err := rows.Scan(&k.Key, &k.Count, &out.Total, &out.Distinct); err != nil {
			return observability.Ranking{}, err
		}
		out.Keys = append(out.Keys, k)
	}
	return out, rows.Err()
}
