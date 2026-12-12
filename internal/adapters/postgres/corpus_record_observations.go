package postgres

import (
	"strings"

	"github.com/jackc/pgx/v5"
)

// The reconciler and explicit backfills still use the ungated key set.
var legacyQueueObservationKeysSQL = strings.Replace(queueObservationKeysSQL,
	" ORDER BY", " WHERE NOT "+parallelJournalSQL+" ORDER BY", 1)

// Canonical locks precede ledger locks. Lock the entire ledger set in one
// statement, then read canonical state in the next READ COMMITTED snapshot.
// Aggregate writes follow the same table/key order in every batch. The before
// snapshot supplies the former keys without persisting them on the ledger.
// Its ctid is used only inside this statement on the already locked rows.
// See queueRecordObservationSQL for the ordered key bounds.
// Pass only emptied bucket keys to the following statements. The setting
// is transaction-local and overwritten by every invocation in the batch.
// Deletes need a new snapshot to see the upserts that emptied the buckets.
var corpusRecordObservationSQL = []string{
	`INSERT INTO corpus_record_observations(organization,record_id)
 SELECT DISTINCT organization,record_id FROM (` + queueObservationKeysSQL + `) k
 ORDER BY organization,record_id ON CONFLICT DO NOTHING`,
	`SELECT o.record_id FROM (` + queueObservationKeysSQL + `) k
 JOIN LATERAL (SELECT record_id FROM corpus_record_observations o
 WHERE (o.organization,o.record_id)=(k.organization,k.record_id) LIMIT 1 FOR UPDATE) o ON true`,
	`WITH before AS MATERIALIZED (
 SELECT o.* FROM (` + queueObservationKeysSQL + `) k
 JOIN LATERAL (SELECT o.ctid AS tid,o.* FROM corpus_record_observations o
 WHERE (o.organization,o.record_id)=(k.organization,k.record_id) LIMIT 1) o ON true
 ), states AS MATERIALIZED (
 SELECT b.tid,b.organization,b.record_id,coalesce(r.corpus_id,b.corpus_id) AS corpus_id,
 coalesce(r.namespace,b.namespace) AS namespace,
 coalesce(CASE
  WHEN r.id IS NULL THEN b.connector_id
  WHEN v.id IS NOT NULL THEN
   (SELECT connector_instance_id FROM accepted_revisions
    WHERE organization=b.organization AND (record_id,slot) BETWEEN (b.record_id,v.slot) AND (b.record_id,v.slot)
    ORDER BY record_id,slot LIMIT 1)
  ELSE
   (SELECT connector_instance_id FROM accepted_revisions
    WHERE organization=b.organization AND version_id BETWEEN r.desired_version_id AND r.desired_version_id
    AND accepted_at IS NOT NULL ORDER BY version_id LIMIT 1)
  END,'unknown') AS connector_id,
 CASE WHEN r.id IS NULL THEN b.shard ELSE (hashtextextended(r.id,0) & 15)::smallint END AS shard,
 CASE WHEN r.id IS NULL THEN b.hour ELSE date_trunc('hour',r.current_accepted_at,'UTC') END AS hour,
 r.id IS NOT NULL AS catalog,
 coalesce(v.baseline_ready AND NOT v.quarantined AND NOT r.withdrawn AND
 NOT EXISTS(SELECT FROM tombstones t WHERE (t.organization,t.record_id)=(b.organization,r.id)),false) AS eligible
 FROM before b
 LEFT JOIN LATERAL (
  SELECT organization,id,corpus_id,namespace,current_version_id,desired_version_id,current_accepted_at,withdrawn
  FROM records WHERE (organization,id)>=(b.organization,b.record_id) ORDER BY organization,id LIMIT 1
 ) r ON (r.organization,r.id)=(b.organization,b.record_id)
 LEFT JOIN LATERAL (
  SELECT id,slot,baseline_ready,quarantined FROM record_versions
  WHERE organization=b.organization AND id BETWEEN r.current_version_id AND r.current_version_id
  ORDER BY id LIMIT 1
 ) v ON true
 ), updated AS (
 UPDATE corpus_record_observations o SET corpus_id=s.corpus_id,namespace=s.namespace,
 connector_id=s.connector_id,shard=s.shard,hour=s.hour,catalog=s.catalog,eligible=s.eligible
 FROM states s WHERE o.ctid=s.tid AND (o.organization,o.record_id)=(s.organization,s.record_id)
 AND (o.corpus_id,o.namespace,o.connector_id,o.shard,o.hour,o.catalog,o.eligible)
 IS DISTINCT FROM (s.corpus_id,s.namespace,s.connector_id,s.shard,s.hour,s.catalog,s.eligible)
 RETURNING o.organization,o.record_id,o.corpus_id,o.namespace,o.connector_id,o.shard,o.hour,o.catalog,o.eligible
 ), changes AS MATERIALIZED (
 SELECT b.organization,b.corpus_id,b.namespace,b.connector_id,b.shard,b.hour,b.catalog,b.eligible,-1 AS sign
 FROM before b JOIN updated u USING(organization,record_id)
 UNION ALL
 SELECT organization,corpus_id,namespace,connector_id,shard,hour,catalog,eligible,1 FROM updated
 ), totals AS (
 INSERT INTO corpus_record_totals(organization,corpus_id,shard,eligible,catalog,undated,catalog_undated)
 SELECT organization,corpus_id,shard,sum(eligible::int*sign),sum(catalog::int*sign),
 sum((eligible AND hour IS NULL)::int*sign),sum((catalog AND hour IS NULL)::int*sign)
 FROM changes WHERE corpus_id<>'' GROUP BY organization,corpus_id,shard
 HAVING sum(eligible::int*sign)<>0 OR sum(catalog::int*sign)<>0 OR sum((eligible AND hour IS NULL)::int*sign)<>0 OR sum((catalog AND hour IS NULL)::int*sign)<>0
 ORDER BY organization,corpus_id,shard
 ON CONFLICT(organization,corpus_id,shard) DO UPDATE SET
 eligible=corpus_record_totals.eligible+EXCLUDED.eligible,catalog=corpus_record_totals.catalog+EXCLUDED.catalog,
 undated=corpus_record_totals.undated+EXCLUDED.undated,catalog_undated=corpus_record_totals.catalog_undated+EXCLUDED.catalog_undated
 RETURNING 1
 ), hours AS (
 INSERT INTO corpus_record_hours(organization,corpus_id,hour,shard,eligible,catalog)
 SELECT organization,corpus_id,hour,shard,sum(eligible::int*sign),sum(catalog::int*sign)
 FROM changes
 WHERE (SELECT count(*) FROM totals)>=0 AND corpus_id<>'' AND hour IS NOT NULL GROUP BY organization,corpus_id,hour,shard
 HAVING sum(eligible::int*sign)<>0 OR sum(catalog::int*sign)<>0
 ORDER BY organization,corpus_id,hour,shard
 ON CONFLICT(organization,corpus_id,hour,shard) DO UPDATE SET
 eligible=corpus_record_hours.eligible+EXCLUDED.eligible,catalog=corpus_record_hours.catalog+EXCLUDED.catalog
 RETURNING organization,corpus_id,hour,shard,eligible,catalog
 ), sources AS (
 INSERT INTO corpus_record_sources(organization,corpus_id,namespace,connector_id,shard,eligible,catalog)
 SELECT organization,corpus_id,namespace,connector_id,shard,sum(eligible::int*sign),sum(catalog::int*sign)
 FROM changes
 WHERE (SELECT count(*) FROM hours)>=0 AND corpus_id<>'' GROUP BY organization,corpus_id,namespace,connector_id,shard
 HAVING sum(eligible::int*sign)<>0 OR sum(catalog::int*sign)<>0
 ORDER BY organization,corpus_id,namespace COLLATE "C",connector_id COLLATE "C",shard
 ON CONFLICT(organization,corpus_id,namespace,connector_id,shard) DO UPDATE SET
 eligible=corpus_record_sources.eligible+EXCLUDED.eligible,catalog=corpus_record_sources.catalog+EXCLUDED.catalog
 RETURNING organization,corpus_id,namespace,connector_id,shard,eligible,catalog
 )
 SELECT 1 FROM set_config('quivr.empty_corpus_record_hours', COALESCE((
  SELECT jsonb_agg(jsonb_build_object('organization',organization,'corpus_id',corpus_id,'hour',hour,'shard',shard))
  FROM hours WHERE catalog=0 AND eligible=0
 ),'[]'::jsonb)::text, true) AS hour_keys,
 set_config('quivr.empty_corpus_record_sources', COALESCE((
  SELECT jsonb_agg(jsonb_build_object('organization',organization,'corpus_id',corpus_id,'namespace',namespace,'connector_id',connector_id,'shard',shard))
  FROM sources WHERE catalog=0 AND eligible=0
 ),'[]'::jsonb)::text, true) AS source_keys`,
	`DELETE FROM corpus_record_hours h
 USING jsonb_to_recordset(current_setting('quivr.empty_corpus_record_hours')::jsonb)
   d(organization text,corpus_id text,hour timestamptz,shard smallint)
 WHERE (h.organization,h.corpus_id,h.hour,h.shard)=(d.organization,d.corpus_id,d.hour,d.shard)
   AND h.catalog=0 AND h.eligible=0 AND h.organization=ANY($1::text[]) AND cardinality($2::text[])>0`,
	`DELETE FROM corpus_record_sources s
 USING jsonb_to_recordset(current_setting('quivr.empty_corpus_record_sources')::jsonb)
   d(organization text,corpus_id text,namespace text,connector_id text,shard smallint)
 WHERE (s.organization,s.corpus_id,s.namespace,s.connector_id,s.shard)=(d.organization,d.corpus_id,d.namespace COLLATE "C",d.connector_id COLLATE "C",d.shard)
   AND s.catalog=0 AND s.eligible=0 AND s.organization=ANY($1::text[]) AND cardinality($2::text[])>0`,
}

func queueCorpusRecordObservations(batch *pgx.Batch, organizations, records []string) {
	for _, sql := range corpusRecordObservationSQL {
		batch.Queue(sql, organizations, records)
	}
}
