package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Keep the journal mode fixed until the queue observations commit. The
// checkpoint row serializes dispatchers for the same organization.
const lockDispatchSQL = `WITH mode AS MATERIALIZED (SELECT pg_advisory_xact_lock_shared($2))
 SELECT c.position,c.subscription_after FROM mode CROSS JOIN monitoring_checkpoints c
 WHERE c.organization=$1 FOR UPDATE OF c`

// The safe journal boundary and subscription selection share one snapshot
// after the checkpoint lock, even on a continuation page. Queue observations
// need a fresh snapshot after concurrent indexing has released its locks.
func (s EvaluationStore) dispatch(ctx context.Context, org string, limit int) (int, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var position int64
	var after string
	if err = tx.QueryRow(ctx, lockDispatchSQL, org, journalModeLock).Scan(&position, &after); err != nil {
		return 0, err
	}
	// A subscription cursor belongs only to the oldest unfinished event.
	if after != "" {
		limit = 1
	}
	var processed int
	var parallel bool
	var records []string
	if err = tx.QueryRow(ctx, dispatchSQL, org, position, limit, s.page(), after).Scan(&processed, &records, &parallel); err != nil {
		return 0, err
	}
	if processed == 0 {
		return 0, nil
	}
	if len(records) > 0 {
		orgs := make([]string, len(records))
		for i := range orgs {
			orgs[i] = org
		}
		if err = observeQueueStateInMode(ctx, tx, orgs, records, parallel); err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return processed, nil
}

var dispatchSQL = dispatchEventsSQL + dispatchTargetsSQL + dispatchProgressSQL

// Bound the input to the remaining per-organization event budget and at
// most one page plus an overflow sentinel per event.
var dispatchEventsSQL = `WITH head AS MATERIALIZED (
 SELECT ` + dispatchHeadSQL("$1", "$2::bigint") + ` AS last_sequence,` + parallelJournalSQL + ` AS parallel
), events AS MATERIALIZED (
 SELECT e.sequence,e.corpus_id,e.resource_id,coalesce(e.record_version_id,'') AS version_id,e.event_type,e.trace_context
 FROM change_events e CROSS JOIN head h
 WHERE e.organization=$1 AND e.sequence>$2 AND e.sequence<=h.last_sequence
 AND e.event_type IN ('record.retrieval_ready','record.enrichment_available','record.withdrawn')
 ORDER BY e.sequence LIMIT $3
)`

// A trigger uses the subscription version activated before its position. A
// re-enable never backfills paused work. Enrichment only reconsiders an
// undecided version. A withdrawal goes to every previously alerted
// subscription, even if disabled, using the last match before the tombstone.
//
// Subscription IDs are nonempty. Bound both sides of each join by the
// cursor so a generic plan can seek straight to a late page on both sides.
const dispatchTargetsSQL = `, targets AS MATERIALIZED (
 SELECT e.sequence,e.corpus_id,e.resource_id,t.subscription_id,t.subscription_version_id,t.record_version_id,t.kind,e.trace_context
 FROM events e CROSS JOIN LATERAL (
  (SELECT s.id AS subscription_id,v.id AS subscription_version_id,e.version_id AS record_version_id,'evaluation'::text AS kind
  FROM subscription_corpora sc
  JOIN subscriptions s ON (s.organization,s.id)=(sc.organization,sc.subscription_id)
  JOIN LATERAL (SELECT v.id,v.saved_query_version_id FROM subscription_versions v
   WHERE v.organization=s.organization AND v.subscription_id=s.id AND v.activation_position<e.sequence
   ORDER BY v.activation_position DESC LIMIT 1) v ON true
  JOIN saved_query_versions q ON (q.organization,q.id)=(s.organization,v.saved_query_version_id)
  WHERE e.event_type<>'record.withdrawn' AND e.version_id<>''
  AND sc.organization=$1 AND sc.corpus_id=e.corpus_id AND sc.subscription_id>$5 AND s.id>$5
  AND s.enabled AND e.corpus_id=ANY(q.corpus_ids)
  AND coalesce(s.enabled_position,0)<e.sequence
  AND NOT (e.event_type='record.enrichment_available' AND EXISTS(
   SELECT 1 FROM evaluation_intents d WHERE d.organization=$1 AND d.subscription_version_id=v.id AND d.record_version_id=e.version_id
   AND d.kind='evaluation' AND d.state='done' AND d.outcome IN ` + decidedOutcomes + `))
  ORDER BY s.id LIMIT ($4::int+1))
  UNION ALL
  (SELECT s.id,s.current_version_id,latest.record_version_id,'withdrawal'::text
  FROM (SELECT DISTINCT subscription_id FROM matches
   WHERE organization=$1 AND record_id=e.resource_id AND position<e.sequence AND subscription_id>$5) alerted
  JOIN subscriptions s ON s.organization=$1 AND s.id=alerted.subscription_id AND s.id>$5
  JOIN LATERAL (SELECT m.record_version_id FROM matches m
   WHERE m.organization=$1 AND m.record_id=e.resource_id AND m.subscription_id=s.id
   ORDER BY m.position DESC LIMIT 1) latest ON true
  WHERE e.event_type='record.withdrawn'
  ORDER BY s.id LIMIT ($4::int+1))
 ) t
)`

// Write the complete prefix or one page of the first oversized event.
// On resumption an exactly full page leaves the cursor on this event until
// the next turn, just as a page with further subscriptions does.
const dispatchProgressSQL = `, sizes AS (
 SELECT e.sequence,count(t.subscription_id) AS targets FROM events e
 LEFT JOIN targets t ON t.sequence=e.sequence GROUP BY e.sequence
), oversized AS (
 SELECT min(sequence) AS first_sequence FROM sizes WHERE targets>$4 OR ($5<>'' AND targets=$4)
), complete AS MATERIALIZED (
 SELECT e.sequence FROM events e CROSS JOIN oversized o
 WHERE o.first_sequence IS NULL OR e.sequence<o.first_sequence
), page AS MATERIALIZED (
 SELECT t.* FROM targets t JOIN oversized o ON t.sequence=o.first_sequence
 WHERE NOT EXISTS (SELECT FROM complete)
 ORDER BY t.subscription_id LIMIT $4
), intents AS (
 INSERT INTO evaluation_intents(organization,subscription_version_id,sequence,subscription_id,corpus_id,record_id,record_version_id,kind,trace_context)
 SELECT $1,t.subscription_version_id,t.sequence,t.subscription_id,t.corpus_id,t.resource_id,t.record_version_id,t.kind,t.trace_context
 FROM (SELECT t.* FROM targets t JOIN complete c ON c.sequence=t.sequence
       UNION ALL SELECT * FROM page) t
 ORDER BY t.sequence,t.subscription_id ON CONFLICT DO NOTHING RETURNING record_id
), progress AS (
 SELECT count(*)::int AS processed,max(sequence) AS last_sequence,(SELECT count(*) FROM events) AS considered,
  (SELECT first_sequence FROM oversized) AS oversized,(SELECT max(subscription_id) FROM page) AS resume
 FROM complete
), checkpoint AS (
 UPDATE monitoring_checkpoints c SET position=CASE
  WHEN p.resume IS NOT NULL THEN $2
  WHEN p.processed>0 AND (p.considered=$3 OR p.oversized IS NOT NULL) THEN p.last_sequence
  ELSE h.last_sequence END,subscription_after=coalesce(p.resume,'')
 FROM progress p CROSS JOIN head h WHERE c.organization=$1
 AND (p.processed>0 OR p.resume IS NOT NULL OR (p.considered=0 AND $2<h.last_sequence))
)
SELECT CASE WHEN p.resume IS NOT NULL OR (p.considered=0 AND $2<h.last_sequence) THEN 1 ELSE p.processed END,
 CASE WHEN p.resume IS NOT NULL OR $5<>'' THEN ARRAY(SELECT resource_id FROM events ORDER BY sequence LIMIT 1)
 ELSE (SELECT array_agg(DISTINCT record_id) FROM intents) END,h.parallel
FROM progress p CROSS JOIN head h`
