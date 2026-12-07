package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"github.com/jackc/pgx/v5"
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

func (s MaterializationStore) claimIngestionBatch(ctx context.Context) (content.DispatchBatch, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return content.DispatchBatch{}, err
	}
	defer tx.Rollback(ctx)
	var b content.DispatchBatch
	q, _ := workqueue.Selected(ctx)
	outbox, batches := "ingestion_outbox", "ingestion_batches"
	if q == workqueue.Bulk {
		outbox, batches = "bulk_ingestion_outbox", "bulk_ingestion_batches"
	}
	var raw []byte
	var incoming time.Time
	err = tx.QueryRow(ctx, `SELECT enqueued_at FROM `+outbox+`
WHERE work_queue=$1 AND NOT dispatched
ORDER BY enqueued_at,organization,receipt_id FOR UPDATE SKIP LOCKED LIMIT 1`, q).Scan(&incoming)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return b, err
	}
	var before any
	if !incoming.IsZero() {
		before = incoming
	}
	// Retry persisted groups before handing off newer arrivals. SKIP LOCKED
	// and leases let other dispatchers keep progressing independently.
	err = tx.QueryRow(ctx, `WITH pending AS (
 SELECT id FROM `+batches+` WHERE lease_until<now() AND work_queue=$2
 AND enqueued_at <= COALESCE($1::timestamptz,'infinity'::timestamptz)
 ORDER BY enqueued_at,id FOR UPDATE SKIP LOCKED LIMIT 1
) UPDATE `+batches+` b SET lease_until=now()+interval '5 seconds'
FROM pending p WHERE b.id=p.id RETURNING b.id,b.receipts,b.work_queue`, before, q).Scan(&b.ID, &raw, &b.WorkQueue)
	if err == nil {
		if err = json.Unmarshal(raw, &b.Receipts); err != nil {
			return b, err
		}
		return b, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return b, err
	}
	rows, err := tx.Query(ctx, `WITH pending AS MATERIALIZED (
 SELECT organization,receipt_id FROM `+outbox+`
 WHERE work_queue=$1 AND NOT dispatched
 ORDER BY enqueued_at,organization,receipt_id FOR UPDATE SKIP LOCKED LIMIT 32
), moved AS (
 DELETE FROM `+outbox+` o USING pending p
 WHERE (o.organization,o.receipt_id)=(p.organization,p.receipt_id)
 RETURNING o.organization,o.receipt_id,o.enqueued_at,o.trace_context
) SELECT organization,receipt_id,enqueued_at,trace_context FROM moved ORDER BY enqueued_at,organization,receipt_id`, q)
	if err != nil {
		return b, err
	}
	var oldest time.Time
	var identity []string
	for rows.Next() {
		var d content.Dispatch
		var arrived time.Time
		if err = rows.Scan(&d.Organization, &d.ReceiptID, &arrived, &d.TraceContext); err != nil {
			rows.Close()
			return b, err
		}
		if oldest.IsZero() {
			oldest = arrived
		}
		b.Receipts = append(b.Receipts, d)
		identity = append(identity, d.Organization, d.ReceiptID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return b, err
	}
	if len(b.Receipts) == 0 {
		return b, tx.Commit(ctx)
	}
	b.ID, b.WorkQueue = content.StableID("ingestion-batch-v1", identity...), q
	raw, err = json.Marshal(b.Receipts)
	if err != nil {
		return b, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO `+batches+`(id,receipts,enqueued_at,lease_until,work_queue) VALUES($1,$2,$3,now()+interval '5 seconds',$4)`, b.ID, raw, oldest, b.WorkQueue); err != nil {
		return b, err
	}
	return b, tx.Commit(ctx)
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

// ProgressIfChanged guards the Stage-1 receipt write, including legacy
// normalization and prepared publication callers through the content service.
func (s MaterializationStore) ProgressIfChanged(ctx context.Context, org, id, state, code string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE ingestion_receipts SET processing=$3,error_code=$4
WHERE organization=$1 AND id=$2 AND state='pending'
AND (processing,error_code) IS DISTINCT FROM ($3,$4)`, org, id, state, code)
	return err
}

// LoadStage1 reads Work and its routed inputs in one snapshot. It mirrors
// Work's receipt/accepted revision identity, including the original acceptance
// time when the caller's receipt reused a reserved slot.
func (s NormalizationStore) LoadStage1(ctx context.Context, org, id string, materialization content.MaterializationStore, supersession content.Supersession, source content.BlobSource) (content.Work, bool, *content.Stage1Reads, bool, error) {
	store, sameWork := materialization.(MaterializationStore)
	w := content.Work{Organization: org, ReceiptID: id}
	if !sameWork || store.Pool != s.Pool || !s.sameStage1Stores(supersession, source) {
		return w, false, nil, false, nil
	}

	var command []byte
	var state, desired string
	var normalized bool
	var reads content.Stage1Reads
	b := &reads.Input
	err := s.Pool.QueryRow(ctx, `SELECT rc.record_id,a.command,rc.state,rc.slot,rc.digest,a.version_id,
 a.acceptance_order,a.source_position,coalesce(a.predecessor_id,''),a.source_media_type,
 CASE WHEN rc.acceptance_order=a.acceptance_order THEN rc.accepted_at ELSE (
  SELECT accepted_at FROM ingestion_receipts original
  WHERE (original.organization,original.record_id,original.acceptance_order)=(a.organization,a.record_id,a.acceptance_order)
 ) END, n.version_id IS NOT NULL, coalesce(`+recordGoneSQL+`,false), coalesce(r.desired_version_id,''),
 coalesce(v.blob_id,''),coalesce(v.object_key,''),coalesce(v.sha256,''),coalesce(v.byte_length,0),coalesce(v.media_type,'')
 FROM ingestion_receipts rc
 JOIN accepted_revisions a ON (a.organization,a.record_id,a.slot)=(rc.organization,rc.record_id,rc.slot)
 LEFT JOIN normalizations n ON (n.organization,n.version_id)=(a.organization,a.version_id)
  AND rc.state='pending' AND a.command #>> '{content,kind}'='blob'
 LEFT JOIN records r ON (r.organization,r.id)=(a.organization,a.record_id)
  AND rc.state='pending' AND a.command #>> '{content,kind}'='blob' AND n.version_id IS NULL
 LEFT JOIN verified_blobs v ON v.organization=r.organization AND v.blob_id=a.command #>> '{content,blob_id}'
  AND NOT `+recordGoneSQL+` AND (r.desired_version_id IS NULL OR r.desired_version_id=a.version_id)
 WHERE rc.organization=$1 AND rc.id=$2`, org, id).Scan(&w.RecordID, &command, &state, &w.Slot, &w.Digest,
		&w.VersionID, &w.Order, &w.Position, &w.PredecessorID, &w.Command.SourceMediaType, &w.AcceptedAt,
		&normalized, &reads.Withdrawn, &desired, &b.ID, &b.Blob.Key, &b.Blob.SHA256, &b.Blob.Size, &b.MediaType)
	if err == nil {
		err = json.Unmarshal(command, &w.Command)
	}
	if err != nil || state == "resolved" || w.Command.Content.Kind != "blob" {
		return w, state == "resolved", nil, true, err
	}
	reads.Superseded = desired != "" && desired != w.VersionID
	if b.ID == "" {
		reads.InputErr = content.ErrUnverifiedBlob
	}
	if normalized {
		// Read compact outcomes after releasing the query's connection.
		reads.Outcome, reads.Found, reads.OutcomeErr = s.Normalized(ctx, org, w.VersionID)
		if !reads.Found && reads.OutcomeErr == nil {
			return w, false, nil, true, nil
		}
	}
	return w, false, &reads, true, nil
}

func (s NormalizationStore) sameStage1Stores(supersession content.Supersession, source content.BlobSource) bool {
	supersededStore, sameSupersession := supersession.(NormalizationStore)
	uploads, sameUploads := source.(UploadStore)
	return sameSupersession && sameUploads && supersededStore.Pool == s.Pool && uploads.Pool == s.Pool
}

const stage1ReceiptStateSQL = `SELECT state FROM ingestion_receipts WHERE organization=$1 AND id=$2`

// Stage1Resolved checks whether another attempt settled a receipt while
// normalization was completing, without decoding its accepted command again.
func (s MaterializationStore) Stage1Resolved(ctx context.Context, org, id string) (bool, error) {
	var state string
	err := s.Pool.QueryRow(ctx, stage1ReceiptStateSQL, org, id).Scan(&state)
	return state == "resolved", err
}

// Stage1Reads groups receipt-dependent lookups on the same database. Mixed
// store configurations use the ordinary independent reads.
func (s NormalizationStore) Stage1Reads(ctx context.Context, w content.Work, supersession content.Supersession, source content.BlobSource) (content.Stage1Reads, bool, error) {
	var out content.Stage1Reads
	if !s.sameStage1Stores(supersession, source) {
		return out, false, nil
	}
	batch := &pgx.Batch{}
	batch.Queue(stage1ReceiptStateSQL, w.Organization, w.ReceiptID)
	batch.Queue(`SELECT EXISTS(SELECT 1 FROM normalizations WHERE organization=$1 AND version_id=$2)`, w.Organization, w.VersionID)
	batch.Queue(`SELECT `+recordGoneSQL+`, coalesce(r.desired_version_id,'') FROM records r WHERE r.organization=$1 AND r.id=$2`, w.Organization, w.RecordID)
	batch.Queue(`SELECT blob_id,object_key,sha256,byte_length,media_type FROM verified_blobs WHERE organization=$1 AND blob_id=$2`, w.Organization, w.Command.Content.BlobID)
	rows := s.Pool.SendBatch(ctx, batch)
	defer rows.Close()
	var state string
	if err := rows.QueryRow().Scan(&state); err != nil {
		return out, true, err
	}
	if state == "resolved" {
		out.Resolved = true
		return out, true, rows.Close()
	}
	var normalized bool
	if err := rows.QueryRow().Scan(&normalized); err != nil {
		return out, true, err
	}
	if normalized {
		// Compact outcomes can require an object read. Release the batch
		// connection before opening the ordinary outcome reader.
		if err := rows.Close(); err != nil {
			return out, true, err
		}
		var err error
		out.Outcome, out.Found, err = s.Normalized(ctx, w.Organization, w.VersionID)
		if err == nil && !out.Found {
			// Quarantine reprocessing removed the outcome between reads.
			// Let the ordinary path repeat its eligibility checks.
			return out, false, nil
		}
		return out, true, err
	}
	var desired string
	if err := rows.QueryRow().Scan(&out.Withdrawn, &desired); err != nil {
		return out, true, err
	}
	out.Superseded = desired != "" && desired != w.VersionID
	if !out.Withdrawn && !out.Superseded {
		b := &out.Input
		out.InputErr = rows.QueryRow().Scan(&b.ID, &b.Blob.Key, &b.Blob.SHA256, &b.Blob.Size, &b.MediaType)
		if errors.Is(out.InputErr, pgx.ErrNoRows) {
			out.InputErr = content.ErrUnverifiedBlob
		} else if out.InputErr != nil {
			return out, true, nil
		}
	}
	return out, true, rows.Close()
}
