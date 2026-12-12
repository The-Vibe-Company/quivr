package postgres

import "github.com/jackc/pgx/v5"

// Queue memberships are derived from the affected Records after their canonical
// writes. Separate statements take a fresh snapshot after observation/counter
// locks; the existing journal batch supplies both arguments and deduplicates work.
//
// Keep the ordered lookups in this query and the two aggregate ledgers.
// On a newly populated table PostgreSQL can cache a plan that scans the
// whole organization for every key. Equal BETWEEN bounds retain the key
// order for multi-row reads. When a unique-key lookup has only a lower
// bound, LIMIT 1 needs an exact join so an absent key cannot match a neighbor.
//
// Read pending receipts once per organization. Before the first ANALYZE the
// planner can choose the pending-time index. Keeping the route filter above
// OFFSET 0 avoids a second index that only bounds the organization.
var queueRecordObservationSQL = []string{
	`INSERT INTO queue_backlog_totals(stripe,queue)
	 SELECT DISTINCT (hashtextextended(o,0)&63)::integer AS stripe,q
	 FROM unnest($1::text[],$2::text[]) orgs(o,r) CROSS JOIN (VALUES('live'),('bulk')) queues(q)
	 WHERE NOT ` + parallelJournalSQL + `
	 ORDER BY stripe,q ON CONFLICT DO NOTHING`,
	`SELECT stripe FROM queue_backlog_totals
	 WHERE stripe IN (SELECT DISTINCT (hashtextextended(o,0)&63)::integer FROM unnest($1::text[],$2::text[]) orgs(o,r))
	 AND NOT ` + parallelJournalSQL + `
	 ORDER BY stripe,queue FOR UPDATE`,
	`WITH keys AS MATERIALIZED (SELECT DISTINCT o AS organization,r AS record_id FROM unnest($1::text[],$2::text[]) k(o,r) WHERE NOT ` + parallelJournalSQL + `),
 eligible AS MATERIALIZED (
  SELECT k.*,r.current_version_id FROM keys k JOIN LATERAL (
   SELECT organization,id,withdrawn,current_version_id FROM records
   WHERE (organization,id)>=(k.organization,k.record_id) ORDER BY organization,id LIMIT 1
  ) r ON (r.organization,r.id)=(k.organization,k.record_id) AND NOT r.withdrawn
  WHERE NOT COALESCE((SELECT true FROM tombstones t WHERE (t.organization,t.record_id)=(k.organization,k.record_id)),false)
 ),
 -- A receipt can predate its revision. An ingestion or enrichment job
 -- on a Version requires the matching revision. Resolve that slot once.
 in_flight AS (
  SELECT rc.organization,rc.record_id,rc.slot,rc.version_id,rc.id AS receipt_id,rc.work_queue,rc.accepted_at,true AS ingestion
  FROM (SELECT organization,array_agg(record_id) AS ids FROM eligible GROUP BY organization) k
  JOIN LATERAL (
   SELECT organization,record_id,id,slot,version_id,work_queue,accepted_at,route_family FROM ingestion_receipts
   WHERE organization=k.organization AND record_id=ANY(k.ids) AND state='pending' OFFSET 0
  ) rc ON rc.route_family='ingestion'
  UNION ALL
  SELECT k.organization,k.record_id,v.slot,v.id,NULL,rc.work_queue,rc.accepted_at,NOT v.baseline_ready
  FROM eligible k JOIN LATERAL (
   (SELECT id,slot,acceptance_order,baseline_ready FROM record_versions
    WHERE organization=k.organization AND record_id BETWEEN k.record_id AND k.record_id
    AND NOT baseline_ready AND NOT quarantined AND processing IN ('queued','running','retrying')
    ORDER BY record_id)
   UNION ALL
   SELECT v.id,v.slot,v.acceptance_order,v.baseline_ready FROM (
    SELECT organization,id,record_id,slot,acceptance_order,baseline_ready,quarantined,enrichment_state
    FROM record_versions WHERE k.current_version_id IS NOT NULL AND (organization,id)>=(k.organization,k.current_version_id)
    ORDER BY organization,id LIMIT 1
   ) v WHERE (v.organization,v.id)=(k.organization,k.current_version_id) AND v.baseline_ready AND NOT v.quarantined
   AND v.record_id=k.record_id AND v.enrichment_state IN ('queued','running','retrying') OFFSET 0
  ) v ON true
  LEFT JOIN LATERAL (
   SELECT organization,record_id,acceptance_order,work_queue,accepted_at FROM ingestion_receipts
   WHERE (organization,record_id,acceptance_order)>=(k.organization,k.record_id,v.acceptance_order)
   ORDER BY organization,record_id,acceptance_order LIMIT 1
  ) rc ON (rc.organization,rc.record_id,rc.acceptance_order)=(k.organization,k.record_id,v.acceptance_order)
 ), work AS (
  SELECT k.organization,k.record_id,CASE WHEN k.work_queue='bulk' THEN 'bulk' ELSE 'live' END AS queue,
   CASE WHEN k.receipt_id IS NULL THEN k.version_id
    ELSE coalesce(nullif(k.version_id,''),ar.version_id,k.receipt_id) END AS document_id,
   least(k.accepted_at,ar.accepted_at) AS admitted_at,k.ingestion,'-infinity'::timestamptz AS ready_at
  FROM in_flight k
  LEFT JOIN LATERAL (
   SELECT record_id,version_id,accepted_at FROM accepted_revisions
   WHERE organization=k.organization AND (record_id,slot) BETWEEN (k.record_id,k.slot) AND (k.record_id,k.slot)
   ORDER BY record_id,slot LIMIT 1
  ) ar ON true
  WHERE k.receipt_id IS NOT NULL OR ar.record_id IS NOT NULL
  UNION ALL
  -- All three kinds of projected work require a materialized Version.
  SELECT k.organization,k.record_id,CASE WHEN j.work_queue='bulk' THEN 'bulk' ELSE 'live' END,
   j.version_id,j.created_at,false,j.ready_at
  FROM eligible k JOIN LATERAL (
   SELECT work_queue,version_id,created_at,'-infinity'::timestamptz AS ready_at FROM ingestion_evaluations
   WHERE (organization,record_id)=(k.organization,k.record_id) AND state='queued'
   UNION ALL
   SELECT work_queue,version_id,created_at,'-infinity' FROM serving_projections
   WHERE (organization,record_id)=(k.organization,k.record_id) AND state='queued'
   UNION ALL
   SELECT 'live',record_version_id,available_at,available_at FROM evaluation_intents
   WHERE (organization,record_id)=(k.organization,k.record_id) AND kind='evaluation' AND state='pending' OFFSET 0
  ) j ON true
  JOIN LATERAL (
   SELECT organization,id FROM record_versions
   WHERE (organization,id)>=(k.organization,j.version_id) ORDER BY organization,id LIMIT 1
  ) v ON (v.organization,v.id)=(k.organization,j.version_id)
  UNION ALL
  SELECT k.organization,k.record_id,'bulk',i.version_id,o.created_at,false,'-infinity'
  FROM eligible k JOIN LATERAL (
   SELECT organization,operation_id,version_id FROM quarantine_reprocess_items
   WHERE (organization,record_id)=(k.organization,k.record_id)
   AND phase IN ('pending','renormalizing','released') OFFSET 0
  ) i ON true JOIN operations o ON (o.organization,o.id)=(i.organization,i.operation_id)
  WHERE o.kind='quarantine_reprocess' AND o.state IN ('queued','running')
 ), desired AS MATERIALIZED (
  SELECT organization,record_id,queue,document_id,
   coalesce(min(admitted_at) FILTER(WHERE ready_at<=statement_timestamp()),min(admitted_at)) AS admitted_at,
   bool_or(ingestion) AS ingestion,min(ready_at) AS ready_at,min(ready_at)<=statement_timestamp() AS ready
  FROM work WHERE document_id<>'' GROUP BY organization,record_id,queue,document_id
 ), existing AS MATERIALIZED (
  SELECT d.* FROM keys k JOIN LATERAL (
   SELECT ctid AS tid,organization,queue,document_id,ready,ingestion FROM queue_backlog_documents
   WHERE (organization,record_id)=(k.organization,k.record_id) OFFSET 0
  ) d ON true
 ), deltas AS (
  SELECT (hashtextextended(organization,0)&63)::integer AS stripe,queue,
   sum(sign) AS pending,sum(CASE WHEN ingestion THEN sign ELSE 0 END) AS ingestion
  FROM (
   SELECT organization,queue,ingestion,-1 AS sign FROM existing WHERE ready
   UNION ALL
   SELECT organization,queue,ingestion,1 FROM desired WHERE ready
  ) changes GROUP BY stripe,queue
 ), updated AS (
  UPDATE queue_backlog_totals t
  SET pending=t.pending+d.pending,ingestion_pending=t.ingestion_pending+d.ingestion
  FROM deltas d WHERE (t.stripe,t.queue)=(d.stripe,d.queue) AND (d.pending<>0 OR d.ingestion<>0)
  RETURNING t.stripe
 ), removed AS (
  DELETE FROM queue_backlog_documents WHERE ctid=ANY(ARRAY(
   SELECT d.tid FROM existing d WHERE NOT EXISTS(
    SELECT FROM desired n WHERE (n.organization,n.queue,n.document_id)=(d.organization,d.queue,d.document_id)
   )
  )) RETURNING document_id
 ), inserted AS (
  INSERT INTO queue_backlog_documents AS d
   (organization,record_id,queue,document_id,admitted_at,ingestion,ready_at,ready)
  SELECT organization,record_id,queue,document_id,admitted_at,ingestion,ready_at,ready FROM desired
  ON CONFLICT(organization,queue,document_id) DO UPDATE SET
   record_id=EXCLUDED.record_id,admitted_at=EXCLUDED.admitted_at,ingestion=EXCLUDED.ingestion,
   ready_at=EXCLUDED.ready_at,ready=EXCLUDED.ready
  WHERE (d.record_id,d.admitted_at,d.ingestion,d.ready_at,d.ready)
   IS DISTINCT FROM (EXCLUDED.record_id,EXCLUDED.admitted_at,EXCLUDED.ingestion,EXCLUDED.ready_at,EXCLUDED.ready)
  RETURNING document_id
 ) SELECT 1`,
}

func queueRecordAggregateObservations(batch *pgx.Batch, organizations, records []string, force bool) {
	for _, sql := range queueRecordObservationSQL {
		if force {
			sql = forceParallelQueueSQL(sql)
		}
		batch.Queue(sql, organizations, records)
	}
}
