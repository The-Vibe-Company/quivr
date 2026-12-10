package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Metric totals retain their work-item units and initialization state. A read
// never scans source work; the arrival index visits at most one pending item.
func queueMetricBacklog(ctx context.Context, pool *pgxpool.Pool, source string) (pending, erroring int64, age float64, err error) {
	err = pool.QueryRow(ctx, `SELECT coalesce(sum(t.pending),0)::bigint,coalesce(sum(t.erroring),0)::bigint,
	coalesce(extract(epoch FROM statement_timestamp()-(SELECT admitted_at FROM queue_metric_items WHERE source=$1 ORDER BY admitted_at LIMIT 1)),0)::double precision
	 FROM queue_metric_bootstrap b LEFT JOIN queue_metric_totals t ON t.source=b.source
	 WHERE b.source=$1 AND b.initialized
	 AND NOT EXISTS(SELECT FROM parallel_queue_observations WHERE revision<>applied_revision AND dirty_since<=statement_timestamp()-interval '1 minute')
	 AND ($1<>'delivery' OR NOT EXISTS(SELECT FROM queue_scope_reconciliation WHERE kind='delivery')) GROUP BY b.source`, source).Scan(&pending, &erroring, &age)
	return
}

type queueMetricBootstrapState struct {
	source      string
	org         string
	id          string
	sequence    int64
	fast        bool
	dirtyRepair bool
	keys        []queueMetricKey
}

// queueMetricBootstrapPageSQL keeps the source and stored-item streams
// independently bounded before they are merged. This prevents a large stream
// of old metric items from starving canonical source rows (or vice versa).
func queueMetricBootstrapPageSQL(source string) string {
	const prefix = `WITH canonical AS MATERIALIZED (`
	const suffix = `), stored AS MATERIALIZED (
 SELECT organization,work_id,sequence
 FROM queue_metric_items
 WHERE source='%s' AND (organization,work_id,sequence)>($1,$2,$3)
 ORDER BY organization,work_id,sequence LIMIT $4
)
SELECT organization,work_id,sequence FROM (
 SELECT organization,work_id,sequence FROM canonical
 UNION
 SELECT organization,work_id,sequence FROM stored
) keys
ORDER BY organization,work_id,sequence LIMIT $4`
	switch source {
	case "delivery":
		return prefix + `
 SELECT organization,id AS work_id,0::bigint AS sequence
 FROM deliveries
 WHERE (organization,id)>($1,$2)
 ORDER BY organization,id
		LIMIT $4` + "\n" + fmt.Sprintf(suffix, source)
	case "evaluation":
		return prefix + `
 SELECT organization,subscription_version_id AS work_id,sequence
 FROM evaluation_intents
 WHERE (organization,subscription_version_id,sequence)>($1,$2,$3)
 ORDER BY organization,subscription_version_id,sequence
		LIMIT $4` + "\n" + fmt.Sprintf(suffix, source)
	case "ingestion":
		return prefix + `
 SELECT organization,id AS work_id,0::bigint AS sequence
 FROM ingestion_receipts
 WHERE (organization,id)>($1,$2)
 ORDER BY organization,id
		LIMIT $4` + "\n" + fmt.Sprintf(suffix, source)
	default:
		panic("unknown queue metric source: " + source)
	}
}

// collectQueueMetricBootstrapPages sends every due source's bounded page in one
// exchange. Each queued statement keeps its own snapshot and row order; only
// the per-source round trips are removed.
func collectQueueMetricBootstrapPages(ctx context.Context, tx pgx.Tx, states []queueMetricBootstrapState, limit int) error {
	if len(states) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for i := range states {
		state := &states[i]
		batch.Queue(queueMetricBootstrapPageSQL(state.source), state.org, state.id, state.sequence, limit)
	}
	results := tx.SendBatch(ctx, batch)
	for i := range states {
		state := &states[i]
		rows, err := results.Query()
		if err != nil {
			_ = results.Close()
			return err
		}
		keys := make([]queueMetricKey, 0, limit)
		for rows.Next() {
			key := queueMetricKey{source: state.source}
			if err := rows.Scan(&key.org, &key.id, &key.sequence); err != nil {
				rows.Close()
				_ = results.Close()
				return err
			}
			keys = append(keys, key)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			_ = results.Close()
			return err
		}
		state.keys = keys
	}
	return results.Close()
}

// advanceQueueMetricBootstrapCursors writes every source cursor in one
// set-based statement. The source primary key makes the update idempotent and
// keeps the same commit, initialization and repair-delay semantics.
const advanceQueueMetricBootstrapCursorsSQL = `UPDATE queue_metric_bootstrap b
 SET organization=u.organization,work_id=u.work_id,sequence=u.sequence,
     initialized=b.initialized OR u.complete,
     next_run=CASE WHEN u.delay=0 THEN '-infinity'::timestamptz
      ELSE statement_timestamp()+make_interval(secs=>u.delay) END
 FROM unnest($1::text[],$2::text[],$3::text[],$4::bigint[],$5::boolean[],$6::double precision[])
   AS u(source,organization,work_id,sequence,complete,delay)
 WHERE b.source=u.source`

func advanceQueueMetricBootstrapCursors(ctx context.Context, tx pgx.Tx, states []queueMetricBootstrapState, limit int) (bool, error) {
	var more bool
	if len(states) == 0 {
		return more, nil
	}
	sources := make([]string, len(states))
	orgs := make([]string, len(states))
	ids := make([]string, len(states))
	sequences := make([]int64, len(states))
	complete := make([]bool, len(states))
	delays := make([]float64, len(states))
	for i := range states {
		state := &states[i]
		done := len(state.keys) < limit
		org, id, sequence := "", "", int64(0)
		if !done {
			last := state.keys[len(state.keys)-1]
			org, id, sequence = last.org, last.id, last.sequence
		}
		sources[i], orgs[i], ids[i], sequences[i] = state.source, org, id, sequence
		complete[i] = done
		delays[i] = queueRepairDelay(done, state.fast, state.dirtyRepair).Seconds()
		more = more || (state.fast && !done)
	}
	_, err := tx.Exec(ctx, advanceQueueMetricBootstrapCursorsSQL, sources, orgs, ids, sequences, complete, delays)
	return more, err
}

func ensureQueueMetricState(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `INSERT INTO queue_metric_bootstrap(source)
 SELECT source FROM unnest($1::text[]) sources(source)
 ON CONFLICT(source) DO NOTHING`, queueMetricSources); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `WITH wanted AS (
	 SELECT source,stripe FROM unnest($1::text[]) sources(source)
	 CROSS JOIN generate_series(0,63) stripes(stripe)
	 ORDER BY source,stripe
 )
 INSERT INTO queue_metric_totals(source,stripe)
	 SELECT source,stripe FROM wanted
	 ON CONFLICT(source,stripe) DO NOTHING`, queueMetricSources)
	return err
}

// advanceQueueMetricBootstrap initializes each source in resumable keyset
// pages. The same cursor supports explicit full repair and throttled audits.
// Stored metric keys are paged with canonical rows so a missing source row can
// still be removed. Normal writes are captured independently of these walks.
func advanceQueueMetricBootstrap(ctx context.Context, tx pgx.Tx, limit int) (more bool, err error) {
	if limit <= 0 {
		return false, nil
	}
	if err = ensureQueueMetricState(ctx, tx); err != nil {
		return false, err
	}

	// Take all due cursor locks before acquiring any metric stripes. Read
	// the rollout switch in the same snapshot as the due cursors.
	rows, err := tx.Query(ctx, `WITH policy AS (
 SELECT COALESCE((SELECT dirty_repair FROM queue_backlog_bootstrap WHERE singleton),false) AS dirty_repair
 )
 SELECT b.source,b.organization,b.work_id,b.sequence,
 NOT policy.dirty_repair OR NOT b.initialized OR b.next_run='-infinity',policy.dirty_repair
 FROM queue_metric_bootstrap b CROSS JOIN policy
 WHERE b.source=ANY($1::text[]) AND (NOT b.initialized OR b.next_run<=statement_timestamp())
 ORDER BY b.source FOR UPDATE OF b`, queueMetricSources)
	if err != nil {
		return false, err
	}
	states, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueMetricBootstrapState, error) {
		var state queueMetricBootstrapState
		err := row.Scan(&state.source, &state.org, &state.id, &state.sequence, &state.fast, &state.dirtyRepair)
		return state, err
	})
	if err != nil {
		return false, err
	}
	if err = collectQueueMetricBootstrapPages(ctx, tx, states, limit); err != nil {
		return false, err
	}
	observed := make([]queueMetricKey, 0, len(states)*limit)
	for i := range states {
		observed = append(observed, states[i].keys...)
	}

	if len(observed) > 0 {
		if err = observeQueueMetricKeysForced(ctx, tx, observed); err != nil {
			return false, err
		}
	}

	return advanceQueueMetricBootstrapCursors(ctx, tx, states, limit)
}
