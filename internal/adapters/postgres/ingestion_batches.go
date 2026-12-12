package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ClaimIngestionBatches transfers bounded, arrival-ordered receipt groups to
// durable workflow intents. A crash before commit leaves the original outbox;
// a crash after commit recovers the same group and workflow ID.
func (s MaterializationStore) ClaimIngestionBatches(ctx context.Context, limit int) ([]content.DispatchBatch, error) {
	if _, selected := workqueue.Selected(ctx); !selected {
		live, err := s.ClaimIngestionBatches(workqueue.WithClass(ctx, workqueue.Live), limit)
		if err != nil || len(live) >= limit {
			return live, err
		}
		bulk, err := s.ClaimIngestionBatches(workqueue.WithClass(ctx, workqueue.Bulk), limit-len(live))
		return append(live, bulk...), err
	}
	var out []content.DispatchBatch
	for range limit {
		b, err := s.claimIngestionBatch(ctx)
		if err != nil {
			return out, err
		}
		if b.ID == "" {
			break
		}
		out = append(out, b)
		if len(b.Receipts) < 32 {
			// The next poll collects later arrivals; this claim does not chase
			// them into additional tiny workflows while acceptance is ongoing.
			break
		}
	}
	return out, nil
}

// ingestionClaimSQL probes the oldest unlocked arrival, reclaims an expired
// persisted group no newer than it, and otherwise moves up to 32 arrivals out
// of the outbox, all in one statement. Lock order matches the former separate
// statements: arrival probe, batch lease, then the moved arrivals. The move is
// gated by an uncorrelated NOT EXISTS, so a reclaim locks no further arrivals.
// The probe row is already held by this transaction, so SKIP LOCKED keeps it.
const ingestionClaimSQL = `WITH incoming AS MATERIALIZED (
 SELECT enqueued_at FROM %[1]s
 WHERE work_queue=$1 AND NOT dispatched
 ORDER BY enqueued_at,organization,receipt_id FOR UPDATE SKIP LOCKED LIMIT 1
), pending AS (
 SELECT id FROM %[2]s WHERE lease_until<now() AND work_queue=$1
 AND enqueued_at <= COALESCE((SELECT enqueued_at FROM incoming),'infinity'::timestamptz)
 ORDER BY enqueued_at,id FOR UPDATE SKIP LOCKED LIMIT 1
), reclaimed AS (
 UPDATE %[2]s b SET lease_until=now()+interval '5 seconds'
 FROM pending p WHERE b.id=p.id RETURNING b.id,b.receipts,b.work_queue
), picked AS MATERIALIZED (
 SELECT organization,receipt_id FROM %[1]s
 WHERE work_queue=$1 AND NOT dispatched AND NOT EXISTS (SELECT FROM reclaimed)
 ORDER BY enqueued_at,organization,receipt_id FOR UPDATE SKIP LOCKED LIMIT 32
), moved AS (
 DELETE FROM %[1]s o USING picked p
 WHERE (o.organization,o.receipt_id)=(p.organization,p.receipt_id)
 RETURNING o.organization,o.receipt_id,o.enqueued_at,o.trace_context
) SELECT id,receipts,work_queue,NULL,NULL,NULL,NULL FROM reclaimed
UNION ALL
SELECT NULL,NULL,NULL,organization,receipt_id,enqueued_at,trace_context FROM moved
ORDER BY 6,4,5`

const ingestionBatchInsertSQL = `INSERT INTO %s(id,receipts,enqueued_at,lease_until,work_queue) VALUES($1,$2,$3,now()+interval '5 seconds',$4)`

var (
	liveIngestionClaimSQL    = fmt.Sprintf(ingestionClaimSQL, "ingestion_outbox", "ingestion_batches")
	bulkIngestionClaimSQL    = fmt.Sprintf(ingestionClaimSQL, "bulk_ingestion_outbox", "bulk_ingestion_batches")
	liveIngestionBatchInsert = fmt.Sprintf(ingestionBatchInsertSQL, "ingestion_batches")
	bulkIngestionBatchInsert = fmt.Sprintf(ingestionBatchInsertSQL, "bulk_ingestion_batches")
)

// claimIngestionBatch takes two exchanges: BEGIN travels with the combined
// claim, and COMMIT travels with the new group's INSERT when arrivals moved.
func (s MaterializationStore) claimIngestionBatch(ctx context.Context) (content.DispatchBatch, error) {
	var b content.DispatchBatch
	q, _ := workqueue.Selected(ctx)
	claim, insert := liveIngestionClaimSQL, liveIngestionBatchInsert
	if q == workqueue.Bulk {
		claim, insert = bulkIngestionClaimSQL, bulkIngestionBatchInsert
	}
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return b, err
	}
	defer conn.Release()
	// BEGIN travels with the claim, so roll back an open transaction before
	// returning the connection on any unsuccessful claim. Release discards a
	// connection that is still inside a transaction if the rollback fails.
	defer func() {
		if conn.Conn().PgConn().TxStatus() != 'I' {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_, _ = conn.Exec(cleanup, "rollback")
		}
	}()

	var raw []byte
	var oldest time.Time
	var identity []string
	setup := &pgx.Batch{}
	setup.Queue("begin")
	setup.Queue(claim, q).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id, queue, org, receipt, trace *string
			var arrived *time.Time
			if err := rows.Scan(&id, &raw, &queue, &org, &receipt, &arrived, &trace); err != nil {
				return err
			}
			if id != nil {
				b.ID, b.WorkQueue = *id, *queue
				continue
			}
			if oldest.IsZero() {
				oldest = *arrived
			}
			b.Receipts = append(b.Receipts, content.Dispatch{Organization: *org, ReceiptID: *receipt, TraceContext: *trace})
			identity = append(identity, *org, *receipt)
		}
		return rows.Err()
	})
	if err = conn.SendBatch(ctx, setup).Close(); err != nil {
		return b, err
	}

	finish := &pgx.Batch{}
	switch {
	case b.ID != "":
		// Retry persisted groups before handing off newer arrivals. SKIP
		// LOCKED and leases let other dispatchers keep progressing.
		if err = json.Unmarshal(raw, &b.Receipts); err != nil {
			return b, err
		}
	case len(b.Receipts) > 0:
		b.ID, b.WorkQueue = content.StableID("ingestion-batch-v1", identity...), q
		if raw, err = json.Marshal(b.Receipts); err != nil {
			return b, err
		}
		finish.Queue(insert, b.ID, raw, oldest, b.WorkQueue)
	}
	finish.Queue("commit").Exec(func(tag pgconn.CommandTag) error {
		if tag.String() != "COMMIT" {
			return pgx.ErrTxCommitRollback
		}
		return nil
	})
	return b, conn.SendBatch(ctx, finish).Close()
}

// IngestionBatchDispatched acknowledges only after Temporal durably accepts
// the immutable workflow input. Receipt and journal audit facts are retained.
func (s MaterializationStore) IngestionBatchDispatched(ctx context.Context, id string) error {
	q, selected := workqueue.Selected(ctx)
	if !selected {
		_, err := s.Pool.Exec(ctx, `WITH live AS (DELETE FROM ingestion_batches WHERE id=$1) DELETE FROM bulk_ingestion_batches WHERE id=$1`, id)
		return err
	}
	batches := "ingestion_batches"
	if q == workqueue.Bulk {
		batches = "bulk_ingestion_batches"
	}
	_, err := s.Pool.Exec(ctx, "DELETE FROM "+batches+" WHERE id=$1", id)
	return err
}
