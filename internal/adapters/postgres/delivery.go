package postgres

import (
	"context"
	"strconv"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/monitoring"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DeliveryStore owns delivery work claims and append-only attempt facts.
// Admission and outcome commit under the Organization journal lock, which
// disable and withdrawal also take, and never span network I/O.
type DeliveryStore struct {
	Pool *pgxpool.Pool
	// Organization restricts claims to one Organization (tests); empty claims any.
	Organization string
}

// ClaimDelivery leases one due delivery outbox row.
func (s DeliveryStore) ClaimDelivery(ctx context.Context, lease time.Duration) (monitoring.DeliveryWork, error) {
	works, err := s.ClaimDeliveries(ctx, lease, 1)
	if err != nil {
		return monitoring.DeliveryWork{}, err
	}
	return works[0], nil
}

// queueDeliveryUpdated queues the feed-only delivery.updated event for one
// state transition. It creates no Delivery or outbox work, so it never causes
// a webhook. As with appendEvent, the append must return its position.
func queueDeliveryUpdated(ctx context.Context, batch *pgx.Batch, org, corpusID, deliveryID string, number int, state string) {
	batch.Queue(appendEventSQL, eventArguments(ctx, deliveryStateEvent(org, corpusID, deliveryID, number, state))...).QueryRow(scanDeliveryEventPosition)
}

func scanDeliveryEventPosition(row pgx.Row) error {
	var sequence int64
	return row.Scan(&sequence)
}

// queuePark parks refused work without an attempt.
func queuePark(batch *pgx.Batch, org, deliveryID string, metrics []queueMetricKey) {
	batch.Queue(deliveryParkSQL, org, deliveryID)
	queueMetricObservations(batch, metrics)
}

// queueExhaust ends automatic attempts for a pending Delivery without a new attempt.
func queueExhaust(ctx context.Context, batch *pgx.Batch, org, corpusID, deliveryID string, number int, reason string, metrics []queueMetricKey) {
	batch.Queue(deliveryExhaustSQL, org, deliveryID, reason)
	batch.Queue(deliveryWorkDeleteSQL, org, deliveryID)
	queueDeliveryUpdated(ctx, batch, org, corpusID, deliveryID, number, "exhausted")
	queueMetricObservations(batch, metrics)
}

func attemptID(org, deliveryID string, number int) string {
	return content.StableID("attempt", org, deliveryID, strconv.Itoa(number))
}

// Admit rechecks canonical admission under the journal lock and commits the
// attempt fact with the Delivery's move to delivering. A Delivery found still
// delivering was lost by a crashed worker (its lease expired): its attempt is
// recorded unknown and a fresh attempt is admitted for the same notice.
//
// Refusals are checked before the window: work that is not admissible stays
// pending and parked. Retries are always scheduled no later than the window
// end (the final one exactly at the edge), so work that became due after the
// window end can only be parked work made claimable again (for example by a
// re-enable): it ends exhausted without an attempt, and disabling and
// re-enabling never extends the window. The window starts at the Delivery's
// creation, except for a notice committed while its Subscription was disabled
// (a withdrawal), whose window starts at the re-enable (window_start).
func (s DeliveryStore) Admit(ctx context.Context, w monitoring.DeliveryWork, window time.Duration, configured func(org, destinationID string) bool) (monitoring.AdmittedAttempt, string, error) {
	attempts, refused, errs := s.AdmitDeliveries(ctx, []monitoring.DeliveryWork{w}, window, configured)
	return attempts[0], refused[0], errs[0]
}

func (s DeliveryStore) admit(ctx context.Context, w monitoring.DeliveryWork, window time.Duration, configured func(org, destinationID string) bool) (monitoring.AdmittedAttempt, string, error) {
	var result0 monitoring.AdmittedAttempt
	var result1 string
	err := retryJournalWrite(ctx, "admit", func(ctx context.Context) error {
		var err error
		result0, result1, err = s.admitAttempt(ctx, w, window, configured)
		return err
	})
	return result0, result1, err
}

// deliveryLeaseHeldSQL fences stale claims: a step that outlived its lease
// must not admit work another worker now holds or that an outcome already
// parked. It locks the outbox row before the Delivery row, as every writer does.
const deliveryLeaseHeldSQL = `SELECT EXISTS(SELECT 1 FROM delivery_outbox WHERE organization=$1 AND delivery_id=$2 AND lease_until=$3 AND lease_until>now() FOR UPDATE)`

// deliveryAdmissionSQL is the single-Delivery admission read, formatted once.
var deliveryAdmissionSQL = `SELECT d.state,d.attempt_count,d.destination_id,d.event_id,n.body,m.corpus_id,n.kind,s.enabled,s.deleted,
  ` + recordGoneSQL + `,
  ` + laterNoticesSQL + `,
  coalesce((SELECT o.available_at FROM delivery_outbox o WHERE o.organization=d.organization AND o.delivery_id=d.id)>coalesce(d.window_start,d.created_at)+make_interval(secs => $3::double precision),false)
FROM deliveries d
JOIN matches m ON (m.organization,m.id)=(d.organization,d.match_id)
JOIN monitoring_notices n ON (n.organization,n.event_id)=(d.organization,d.event_id)
JOIN subscriptions s ON (s.organization,s.id)=(m.organization,m.subscription_id)
JOIN records r ON (r.organization,r.id)=(m.organization,m.record_id)
WHERE d.organization=$1 AND d.id=$2 FOR UPDATE OF d`

const (
	deliveryUnknownOutcomeSQL = `INSERT INTO delivery_attempt_outcomes(organization,attempt_id,outcome,error_code,error_message) VALUES($1,$2,'unknown','webhook_outcome_unknown','attempt outcome unknown after worker interruption') ON CONFLICT DO NOTHING`
	deliveryRecoveredSQL      = `UPDATE deliveries SET state='pending',last_outcome='unknown' WHERE organization=$1 AND id=$2`
	deliveryAttemptSQL        = `INSERT INTO delivery_attempts(organization,id,delivery_id,number) VALUES($1,$2,$3,$4)`
	deliveryDeliveringSQL     = `UPDATE deliveries SET state='delivering',attempt_count=$3 WHERE organization=$1 AND id=$2`
	deliveryParkSQL           = `UPDATE delivery_outbox SET available_at='infinity',lease_until='-infinity' WHERE organization=$1 AND delivery_id=$2`
	deliveryExhaustSQL        = `UPDATE deliveries SET state='exhausted',exhausted_reason=$3 WHERE organization=$1 AND id=$2`
	deliveryRescheduleSQL     = `UPDATE delivery_outbox SET available_at=$3,lease_until='-infinity' WHERE organization=$1 AND delivery_id=$2`
	deliveryWorkDeleteSQL     = `DELETE FROM delivery_outbox WHERE organization=$1 AND delivery_id=$2`
)

// readDeliveryAdmission pipelines the per-item admission reads in their
// established order: the journal fence, the Record and Subscription locks, the
// publication proof, the outbox lease fence (outbox lock) and the admission
// read (Delivery lock). Each is its own statement, so every read takes a fresh
// snapshot after the locks before it are held. A pending publication or a lost
// lease returns before the later results are used; the deferred Close drains
// them so the connection stays usable, and the caller rolls back.
func readDeliveryAdmission(ctx context.Context, tx pgx.Tx, w monitoring.DeliveryWork, ids []string, window time.Duration) (deliveryAdmissionGuard, error) {
	var g deliveryAdmissionGuard
	org := w.Organization
	batch := journalBatch(org)
	queueDeliveryResourceLocks(batch, org, ids)
	locks := batch.Len()
	batch.Queue(deliveryPublicationPendingSQL, org, ids)
	batch.Queue(deliveryLeaseHeldSQL, org, w.DeliveryID, w.Lease)
	batch.Queue(deliveryAdmissionSQL, org, w.DeliveryID, window.Seconds())
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	for range locks {
		if _, err := results.Exec(); err != nil {
			return g, err
		}
	}
	var pending bool
	if err := results.QueryRow().Scan(&pending); err != nil {
		return g, err
	}
	if pending {
		return g, ErrJournalUnpublished
	}
	if err := results.QueryRow().Scan(&g.held); err != nil {
		return g, err
	}
	if !g.held {
		return g, nil
	}
	if err := results.QueryRow().Scan(&g.state, &g.count, &g.destination, &g.eventID, &g.body, &g.corpusID, &g.kind, &g.enabled, &g.deleted, &g.withdrawn, &g.later.Corrected, &g.later.NoLongerMatches, &g.elapsed); err != nil {
		return g, err
	}
	return g, results.Close()
}

func (s DeliveryStore) admitAttempt(ctx context.Context, w monitoring.DeliveryWork, window time.Duration, configured func(org, destinationID string) bool) (monitoring.AdmittedAttempt, string, error) {
	org := w.Organization
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return monitoring.AdmittedAttempt{}, "", err
	}
	defer tx.Rollback(ctx)
	ids := []string{w.DeliveryID}
	g, err := readDeliveryAdmission(ctx, tx, w, ids, window)
	if err != nil {
		return monitoring.AdmittedAttempt{}, "", err
	}
	if !g.held {
		return monitoring.AdmittedAttempt{}, "lease_lost", nil
	}
	// Every write below is queued in its established order and sent as one
	// batch; only the unknown-outcome insert, whose row count decides the
	// recovery writes, takes its own round trip.
	writes := &pgx.Batch{}
	metrics := []queueMetricKey{{source: "delivery", org: org, id: w.DeliveryID}}
	switch g.state {
	case "delivered", "exhausted":
		writes.Queue(deliveryWorkDeleteSQL, org, w.DeliveryID)
		queueMetricObservations(writes, metrics)
		if err = tx.SendBatch(ctx, writes).Close(); err != nil {
			return monitoring.AdmittedAttempt{}, "", err
		}
		return monitoring.AdmittedAttempt{}, "terminal", tx.Commit(ctx)
	case "delivering":
		tag, err := tx.Exec(ctx, deliveryUnknownOutcomeSQL, org, attemptID(org, w.DeliveryID, g.count))
		if err != nil {
			return monitoring.AdmittedAttempt{}, "", err
		}
		if tag.RowsAffected() == 1 {
			writes.Queue(deliveryRecoveredSQL, org, w.DeliveryID)
			queueDeliveryUpdated(ctx, writes, org, g.corpusID, w.DeliveryID, g.count, "pending")
		}
	}
	var a monitoring.AdmittedAttempt
	reason := monitoring.AdmissionReason(g.kind, g.enabled, g.deleted, g.withdrawn, g.later)
	switch {
	case !configured(org, g.destination):
		reason = "destination_unavailable"
		queuePark(writes, org, w.DeliveryID, metrics)
	case reason != "":
		queuePark(writes, org, w.DeliveryID, metrics)
	case g.elapsed:
		reason = "window_elapsed"
		queueExhaust(ctx, writes, org, g.corpusID, w.DeliveryID, g.count, reason, metrics)
	default:
		a = monitoring.AdmittedAttempt{Organization: org, DeliveryID: w.DeliveryID, Number: g.count + 1, EventID: g.eventID, DestinationID: g.destination, Body: g.body, TraceContext: w.TraceContext}
		a.AttemptID = attemptID(org, w.DeliveryID, a.Number)
		writes.Queue(deliveryAttemptSQL, org, a.AttemptID, a.DeliveryID, a.Number)
		writes.Queue(deliveryDeliveringSQL, org, a.DeliveryID, a.Number)
		queueDeliveryUpdated(ctx, writes, org, g.corpusID, a.DeliveryID, a.Number, "delivering")
		queueMetricObservations(writes, metrics)
	}
	if err = tx.SendBatch(ctx, writes).Close(); err != nil {
		return monitoring.AdmittedAttempt{}, "", err
	}
	return a, reason, tx.Commit(ctx)
}

// Record appends the attempt outcome once and moves the Delivery: delivered on
// acknowledgement; exhausted on a permanent failure or once its window has
// elapsed; otherwise pending with its work scheduled at the window-bounded
// retry time. An outcome already recorded (for example unknown after a lease
// expiry) is never overwritten.
func (s DeliveryStore) Record(ctx context.Context, a monitoring.AdmittedAttempt, o monitoring.AttemptOutcome, r monitoring.Retry) error {
	return s.RecordDeliveries(ctx, []monitoring.AdmittedAttempt{a}, []monitoring.AttemptOutcome{o}, []monitoring.Retry{r})[0]
}

func (s DeliveryStore) record(ctx context.Context, a monitoring.AdmittedAttempt, o monitoring.AttemptOutcome, r monitoring.Retry) error {
	err := retryJournalWrite(ctx, "record", func(ctx context.Context) error {
		return s.recordAttempt(ctx, a, o, r)
	})
	return err
}

// deliveryRecordOutcomeSQL appends the outcome once and, only when this call
// appended it, moves the Delivery. The window is judged on the database clock
// from the Delivery's window start (its creation, or the re-enable for a
// notice committed while disabled); every wait, including a receiver's
// Retry-After, is capped at the window end so one final attempt can happen at
// the edge. The first column reports the append; the rest are NULL unless the
// Delivery moved.
const deliveryRecordOutcomeSQL = `WITH outcome AS (
  INSERT INTO delivery_attempt_outcomes(organization,attempt_id,outcome,http_status,error_code,error_message) VALUES($1,$7,$4,$8,$9,left($10,200)) ON CONFLICT DO NOTHING RETURNING attempt_id),
moved AS (
  UPDATE deliveries d SET
  state=CASE WHEN $4='acknowledged' THEN 'delivered' WHEN $4='permanent_error' OR now()>=coalesce(d.window_start,d.created_at)+make_interval(secs => $6::double precision) THEN 'exhausted' ELSE 'pending' END,
  exhausted_reason=CASE WHEN $4='acknowledged' THEN '' WHEN $4='permanent_error' THEN 'permanent_error' WHEN now()>=coalesce(d.window_start,d.created_at)+make_interval(secs => $6::double precision) THEN 'window_elapsed' ELSE '' END,
  last_outcome=$4
  FROM matches m
  WHERE EXISTS(SELECT FROM outcome) AND d.organization=$1 AND d.id=$2 AND d.state='delivering' AND d.attempt_count=$3 AND (m.organization,m.id)=(d.organization,d.match_id)
  RETURNING m.corpus_id,d.state,LEAST(now()+make_interval(secs => $5::double precision),coalesce(d.window_start,d.created_at)+make_interval(secs => $6::double precision)) AS next)
SELECT EXISTS(SELECT FROM outcome),moved.corpus_id,moved.state,moved.next FROM (SELECT) AS one LEFT JOIN moved ON true`

func (s DeliveryStore) recordAttempt(ctx context.Context, a monitoring.AdmittedAttempt, o monitoring.AttemptOutcome, r monitoring.Retry) error {
	org := a.Organization
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var status any
	if o.HTTPStatus != 0 {
		status = o.HTTPStatus
	}
	// One batch: the journal fence, the outbox then Delivery locks, and the
	// guarded outcome append with its Delivery transition.
	var appended bool
	var corpusID, state *string
	var next *time.Time
	reads := journalBatch(org)
	reads.Queue(`SELECT delivery_id FROM delivery_outbox WHERE organization=$1 AND delivery_id=$2 FOR UPDATE`, org, a.DeliveryID)
	reads.Queue(`SELECT id FROM deliveries WHERE organization=$1 AND id=$2 FOR UPDATE`, org, a.DeliveryID)
	reads.Queue(deliveryRecordOutcomeSQL, org, a.DeliveryID, a.Number, o.Outcome, r.Delay.Seconds(), r.Window.Seconds(), a.AttemptID, status, o.ErrorCode, o.ErrorMessage).QueryRow(func(row pgx.Row) error {
		return row.Scan(&appended, &corpusID, &state, &next)
	})
	if err = tx.SendBatch(ctx, reads).Close(); err != nil {
		return err
	}
	// An outcome already recorded (for example unknown after a lease expiry)
	// is never overwritten, and nothing is committed.
	if !appended {
		return nil
	}
	// The attempt is stale (no longer the delivering one): keep its outcome.
	if state == nil {
		return tx.Commit(ctx)
	}
	writes := &pgx.Batch{}
	queueDeliveryUpdated(ctx, writes, org, *corpusID, a.DeliveryID, a.Number, *state)
	if *state == "pending" {
		writes.Queue(deliveryRescheduleSQL, org, a.DeliveryID, *next)
	} else {
		writes.Queue(deliveryWorkDeleteSQL, org, a.DeliveryID)
	}
	queueMetricObservations(writes, []queueMetricKey{{source: "delivery", org: org, id: a.DeliveryID}})
	if err = tx.SendBatch(ctx, writes).Close(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DeliveryBacklog reads the admissible scheduled delivery work: pending or
// delivering Deliveries whose outbox work is due or waiting for a retry.
// Parked work (refused admission) is not stuck work and is excluded, as is a
// notice committed while its Subscription is disabled whose window has not
// started (it is parked on its first claim).
func (s DeliveryStore) DeliveryBacklog(ctx context.Context) (monitoring.DeliveryBacklog, error) {
	var b monitoring.DeliveryBacklog
	pending, _, age, err := queueMetricBacklog(ctx, s.Pool, "delivery")
	b.Pending = pending
	b.OldestAge = time.Duration(age * float64(time.Second))
	return b, err
}

var _ monitoring.DeliveryStore = DeliveryStore{}
