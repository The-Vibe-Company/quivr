package postgres

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultQueueAttemptLease = 15 * time.Second
	maxQueueAttemptLease     = 5 * time.Minute
)

// QueueTracker owns the durable document-attempt lease used by queue
// observations. A zero Lease uses the bounded default; larger values are
// capped so a dead worker cannot hide active work for an unbounded interval.
// A tracker from NewQueueTracker coalesces the lease writes of its concurrent
// Track calls; a literal QueueTracker writes each attempt's alone.
type QueueTracker struct {
	Pool  *pgxpool.Pool
	Lease time.Duration

	attempts *attemptBatcher
}

// NewQueueTracker returns a tracker whose concurrent Track calls share their
// claim, renewal and release statements: a 48-worker rebuild then commits a
// few lease statements per batch instead of two or more per Version.
func NewQueueTracker(pool *pgxpool.Pool, lease time.Duration) QueueTracker {
	t := QueueTracker{Pool: pool, Lease: lease}
	t.attempts = newAttemptBatcher(pool, t.leaseDuration())
	return t
}

var _ workqueue.Tracker = QueueTracker{}

// errLeaseLost reports that another attempt took the row's fencing token.
var errLeaseLost = errors.New("workqueue: lease lost")

func (t QueueTracker) leaseDuration() time.Duration {
	lease := t.Lease
	if lease <= 0 {
		lease = defaultQueueAttemptLease
	}
	if lease > maxQueueAttemptLease {
		lease = maxQueueAttemptLease
	}
	return lease
}

func (t QueueTracker) validate(org, kind, workID, documentID string) error {
	if t.Pool == nil {
		return errors.New("workqueue: nil postgres pool")
	}
	for name, value := range map[string]string{
		"organization": org,
		"kind":         kind,
		"work_id":      workID,
		"document_id":  documentID,
	} {
		if value == "" {
			return errors.New("workqueue: empty " + name)
		}
	}
	return nil
}

// Track claims one document attempt, renews its lease while run executes and
// releases it with the latest fencing token. The row is an observation only:
// run receives ctx unchanged and Track returns run's result. A failed claim,
// renewal or release is logged and leaves the row to expire. A retry
// takes the row over; Temporal and the batch and operation leases, not this
// row, keep two workers off the same document.
func (t QueueTracker) Track(ctx context.Context, org, kind, workID, documentID string, run func(context.Context) error) error {
	if run == nil {
		return errors.New("workqueue: nil tracked function")
	}
	if err := t.validate(org, kind, workID, documentID); err != nil {
		return err
	}
	failed := func(step string, err error) {
		slog.WarnContext(ctx, "work tracking failed; the work continues", "event", "quivr.workqueue.tracking_failed",
			"step", step, "kind", kind, "work_id", workID, "error", err.Error())
	}
	attempts := t.attempts
	if attempts == nil {
		attempts = newAttemptBatcher(t.Pool, t.leaseDuration())
	}
	key := attemptKey{organization: org, kind: kind, workID: workID, documentID: documentID}
	claim := attempts.claims.do(ctx, key)
	if claim.err != nil {
		failed("claim", claim.err)
		return run(ctx)
	}
	held := &trackedAttempt{held: claim.heldAttempt, failed: failed}
	attempts.hold(held)
	defer func() {
		attempts.drop(held)
		timeout := attempts.lease
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) > 0 {
			timeout = min(timeout, time.Until(deadline))
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		if release := attempts.releases.do(cleanup, held.held); release.err != nil {
			failed("release", release.err)
		}
	}()
	return run(ctx)
}

func (t QueueTracker) claim(ctx context.Context, org, kind, workID, documentID string, lease time.Duration) (int64, error) {
	key := attemptKey{organization: org, kind: kind, workID: workID, documentID: documentID}
	claimed, err := claimQueueAttempts(ctx, t.Pool, []attemptKey{key}, lease)
	if err != nil {
		return 0, err
	}
	held, ok := claimed[key]
	if !ok {
		return 0, pgx.ErrNoRows
	}
	return held.token, nil
}

func (t QueueTracker) renew(ctx context.Context, org, kind, workID, documentID string, token int64, lease time.Duration) (int64, error) {
	held := heldAttempt{key: attemptKey{organization: org, kind: kind, workID: workID, documentID: documentID}, token: token}
	renewed, err := renewQueueAttempts(ctx, t.Pool, []heldAttempt{held}, lease)
	if err != nil {
		return 0, err
	}
	if _, ok := renewed[held.key]; !ok {
		return token, errLeaseLost
	}
	return token, nil
}

func (t QueueTracker) release(ctx context.Context, org, kind, workID, documentID string, token int64) error {
	held := heldAttempt{key: attemptKey{organization: org, kind: kind, workID: workID, documentID: documentID}, token: token}
	released, err := releaseQueueAttempts(ctx, t.Pool, []heldAttempt{held})
	if err != nil {
		return err
	}
	if _, ok := released[held.key]; !ok {
		return errLeaseLost
	}
	return nil
}

func queueBacklogSQL() string {
	// Publication sees counters, leases and arrivals in one statement snapshot.
	// Only the execution-sized attempt set is enumerated; waiting documents are
	// point-read for active exclusions and the oldest indexed admission.
	return `WITH active_attempts AS MATERIALIZED (
 SELECT CASE
          WHEN a.kind='alert' THEN 'live'
          WHEN a.kind IN ('bulk','rebuild','retrieval_configuration','backfill','quarantine_reprocess','operation')
            OR COALESCE(op.kind,'') IN ('projection_rebuild','retrieval_configuration','backfill','quarantine_reprocess') THEN 'bulk'
          WHEN COALESCE(rc.work_queue,ie.work_queue,sp.work_queue)='bulk' THEN 'bulk'
          ELSE 'live'
        END AS queue,
        a.organization,a.document_id,statement_timestamp() AS admitted_at,true AS active,op.id AS operation_id,
        (a.kind='ingestion' AND op.id IS NULL AND (rc.state='pending' OR (NOT av.baseline_ready AND av.processing IN ('queued','running','retrying')))) AS ingestion_active
 FROM queue_document_attempts a
 LEFT JOIN ingestion_receipts rc ON a.organization=rc.organization AND a.work_id=rc.id
 LEFT JOIN ingestion_evaluations ie ON a.organization=ie.organization AND a.work_id=ie.id
 LEFT JOIN serving_projections sp ON a.organization=sp.organization AND a.work_id=sp.id
 LEFT JOIN operations op ON a.organization=op.organization AND a.work_id=op.id
 LEFT JOIN record_versions av ON (av.organization,av.id)=(a.organization,a.document_id)
 LEFT JOIN accepted_revisions aa ON (aa.organization,aa.version_id)=(a.organization,a.document_id)
 LEFT JOIN records dr ON dr.organization=a.organization AND dr.id=COALESCE(av.record_id,aa.record_id,rc.record_id,ie.record_id,sp.record_id)
 WHERE a.lease_until>statement_timestamp()
   AND (a.kind<>'ingestion' OR rc.id IS NULL OR rc.state='pending'
        OR av.id IS NULL
        OR (NOT av.baseline_ready AND av.processing IN ('queued','running','retrying'))
        OR (av.baseline_ready AND av.enrichment_state IN ('queued','running','retrying')))
   AND (a.kind<>'evaluation' OR ie.id IS NULL OR ie.state='queued')
   AND (a.kind NOT IN ('serving','serving_projection') OR sp.id IS NULL OR sp.state='queued')
   AND (a.kind NOT IN ('operation','rebuild','retrieval_configuration','backfill','quarantine_reprocess') OR op.id IS NULL OR op.state IN ('queued','running'))
   AND (a.kind<>'alert' OR EXISTS(SELECT 1 FROM evaluation_intents ai WHERE ai.organization=a.organization AND ai.record_version_id=a.document_id AND ai.kind='evaluation' AND ai.state='pending' AND ai.available_at<=statement_timestamp()))
   AND (dr.id IS NULL OR (NOT dr.withdrawn AND NOT EXISTS(SELECT 1 FROM tombstones dt WHERE dt.organization=dr.organization AND dt.record_id=dr.id)))
), active_documents AS MATERIALIZED (
 SELECT queue,organization,document_id,bool_or(ingestion_active) AS ingestion_active
 FROM active_attempts WHERE document_id<>'' GROUP BY queue,organization,document_id
), active_totals AS (
 SELECT a.queue,count(*) AS active,count(*) FILTER(WHERE d.ready) AS pending,
 count(*) FILTER(WHERE d.ready AND d.ingestion AND a.ingestion_active) AS ingestion_pending
 FROM active_documents a LEFT JOIN queue_backlog_documents d
 ON (d.organization,d.queue,d.document_id)=(a.organization,a.queue,a.document_id)
 GROUP BY a.queue
), pending_totals AS (
 SELECT queue,sum(pending)::bigint AS pending,sum(ingestion_pending)::bigint AS ingestion_pending
 FROM queue_backlog_totals GROUP BY queue
), operation_work AS (
 SELECT o.created_at,
 CASE WHEN o.kind IN ('projection_rebuild','retrieval_configuration') AND NOT o.counters ? 'versions_in_scope'
 THEN GREATEST(1,COALESCE(scope.seen,0)-COALESCE(a.active,0))
 ELSE GREATEST(0,COALESCE((o.counters->>'versions_in_scope')::bigint,(b.estimate->>'versions')::bigint,0)
   - CASE WHEN o.kind='backfill' THEN COALESCE((o.counters->>'versions_done')::bigint,0)+COALESCE((o.counters->>'versions_skipped')::bigint,0)
          ELSE COALESCE((o.counters->>'versions_covered')::bigint,0)+COALESCE((o.counters->>'versions_quarantined')::bigint,0) END
   - COALESCE(a.active,0)) END AS waiting
 FROM operations o
 LEFT JOIN queue_operation_scope_progress scope ON (scope.organization,scope.operation_id)=(o.organization,o.id)
 LEFT JOIN backfills b ON (b.organization,b.operation_id)=(o.organization,o.id)
 LEFT JOIN (
  SELECT organization,operation_id,count(DISTINCT document_id) AS active FROM active_attempts
  WHERE queue='bulk' AND operation_id IS NOT NULL GROUP BY organization,operation_id
 ) a ON (a.organization,a.operation_id)=(o.organization,o.id)
 WHERE o.kind IN ('projection_rebuild','retrieval_configuration','backfill') AND o.state IN ('queued','running')
), operation_totals AS (
 SELECT COALESCE(sum(waiting),0)::bigint AS waiting,min(created_at) FILTER (WHERE waiting>0) AS oldest
 FROM operation_work
), queues(queue) AS (VALUES ('live'::text),('bulk'::text))
SELECT q.queue,
       (t.pending-coalesce(a.pending,0)+CASE WHEN q.queue='bulk' THEN ot.waiting ELSE 0 END)::bigint,
       coalesce(a.active,0)::bigint,
       greatest(0,coalesce(extract(epoch FROM statement_timestamp()-oldest.admitted_at),0),
        CASE WHEN q.queue='bulk' THEN coalesce(extract(epoch FROM statement_timestamp()-ot.oldest),0) ELSE 0 END)::double precision,
       (t.ingestion_pending-coalesce(a.ingestion_pending,0))::bigint
FROM queues q JOIN pending_totals t ON t.queue=q.queue CROSS JOIN operation_totals ot
LEFT JOIN active_totals a ON a.queue=q.queue
LEFT JOIN LATERAL (
 SELECT d.admitted_at FROM queue_backlog_documents d WHERE d.queue=q.queue AND d.ready
 AND NOT EXISTS(SELECT FROM active_documents a WHERE (a.queue,a.organization,a.document_id)=(d.queue,d.organization,d.document_id))
 ORDER BY d.admitted_at,d.organization,d.document_id LIMIT 1
) oldest ON true
ORDER BY CASE q.queue WHEN 'live' THEN 0 ELSE 1 END`
}
