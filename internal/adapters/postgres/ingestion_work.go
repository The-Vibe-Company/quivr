package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

// A second receipt can reuse a reserved slot. All three readers must return
// the Version's original acceptance time, just like the canonical Record read.
const workFieldsSQL = `SELECT rc.record_id,a.command,rc.state,rc.slot,rc.digest,a.version_id,
 a.acceptance_order,a.source_position,coalesce(a.predecessor_id,''),a.source_media_type,
 CASE WHEN rc.acceptance_order=a.acceptance_order THEN rc.accepted_at ELSE (
  SELECT accepted_at FROM ingestion_receipts original
  WHERE (original.organization,original.record_id,original.acceptance_order)=(a.organization,a.record_id,a.acceptance_order)
 ) END`

// Resolve the receipt before joining its revision. Ordering both single-key
// arrays favors the full primary key even before the first ANALYZE.
const workFromSQL = `
 FROM (
  SELECT organization,record_id,slot,digest,state,acceptance_order,accepted_at
  FROM ingestion_receipts
  WHERE organization=ANY(ARRAY[$1::text]) AND id=ANY(ARRAY[$2::text])
  ORDER BY organization,id
 ) rc
 JOIN accepted_revisions a ON (a.organization,a.record_id,a.slot)=(rc.organization,rc.record_id,rc.slot)`

const receiptWorkSQL = workFieldsSQL + workFromSQL
const publicationWorkSQL = workFieldsSQL + `,
 r.id IS NULL OR ` + recordGoneSQL + ` OR coalesce(nullif(r.desired_version_id,'')<>a.version_id,false)` +
	workFromSQL + ` LEFT JOIN ` + revisionRecordSQL + ` ON true`

const pendingBlobSQL = `rc.state='pending' AND a.command #>> '{content,kind}'='blob'`
const loadStage1SQL = workFieldsSQL + `,
 n.version_id IS NOT NULL, coalesce(` + recordGoneSQL + `,false), coalesce(r.desired_version_id,'')` +
	workFromSQL + `
 LEFT JOIN normalizations n ON (n.organization,n.version_id)=(a.organization,a.version_id)
  AND ` + pendingBlobSQL + `
 LEFT JOIN ` + revisionRecordSQL + ` ON ` + pendingBlobSQL + ` AND n.version_id IS NULL`

func (s MaterializationStore) Work(ctx context.Context, org, id string) (content.Work, bool, error) {
	return s.readWork(ctx, org, id, receiptWorkSQL)
}

// PublicationWork joins supersession only when both reads use this database.
// The canonical publication transaction still verifies the reservation.
func (s MaterializationStore) PublicationWork(ctx context.Context, org, id string, supersession content.Supersession) (w content.Work, done, obsolete, handled bool, err error) {
	store, ok := supersession.(NormalizationStore)
	if !ok || store.Pool != s.Pool {
		return w, false, false, false, nil
	}
	w, done, err = s.readWork(ctx, org, id, publicationWorkSQL, &obsolete)
	return w, done, obsolete, true, err
}

// LoadStage1 reads Work and its publication eligibility in one snapshot.
func (s NormalizationStore) LoadStage1(ctx context.Context, org, id string, materialization content.MaterializationStore, supersession content.Supersession, source content.BlobSource) (content.Work, bool, *content.Stage1Reads, bool, error) {
	store, sameWork := materialization.(MaterializationStore)
	if !sameWork || store.Pool != s.Pool || !s.sameStage1Stores(supersession, source) {
		return content.Work{Organization: org, ReceiptID: id}, false, nil, false, nil
	}

	var reads content.Stage1Reads
	var desired string
	var normalized bool
	w, done, err := store.readWork(ctx, org, id, loadStage1SQL, &normalized, &reads.Withdrawn, &desired)
	if err != nil || done || w.Command.Content.Kind != "blob" {
		return w, done, nil, true, err
	}
	reads.Superseded = desired != "" && desired != w.VersionID
	if normalized {
		// Read compact outcomes after releasing the query's connection.
		reads.Outcome, reads.Found, reads.OutcomeErr = s.Normalized(ctx, org, w.VersionID)
		if !reads.Found && reads.OutcomeErr == nil {
			return w, false, nil, true, nil
		}
	}
	return w, false, &reads, true, nil
}

func (s MaterializationStore) readWork(ctx context.Context, org, id, query string, extra ...any) (content.Work, bool, error) {
	w := content.Work{Organization: org, ReceiptID: id}
	var command []byte
	var state string
	dest := []any{&w.RecordID, &command, &state, &w.Slot, &w.Digest,
		&w.VersionID, &w.Order, &w.Position, &w.PredecessorID, &w.Command.SourceMediaType, &w.AcceptedAt}
	if err := s.Pool.QueryRow(ctx, query, org, id).Scan(append(dest, extra...)...); err != nil {
		return w, false, err
	}
	err := json.Unmarshal(command, &w.Command)
	return w, state == "resolved", err
}

func (s MaterializationStore) Progress(ctx context.Context, org, id, state, code string) error {
	_, err := s.Pool.Exec(ctx, "UPDATE ingestion_receipts SET processing=$3,error_code=$4 WHERE organization=$1 AND id=$2 AND state='pending'", org, id, state, code)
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
