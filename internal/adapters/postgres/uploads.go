package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Create stores the session or converges on the same request identity.
func (s UploadStore) Create(ctx context.Context, org, id string, req uploads.Request, objectKey string, expires time.Time) (uploads.Meta, bool, error) {
	canonical, err := json.Marshal(req)
	if err != nil {
		return uploads.Meta{}, false, err
	}
	meta, err := s.scanUpload(s.Pool.QueryRow(ctx, `INSERT INTO uploads(organization,id,request_key,canonical_request,sha256,byte_length,media_type,object_key,expires_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING RETURNING `+uploadColumns,
		org, id, req.Key, canonical, req.SHA256, req.SizeBytes, req.MediaType, objectKey, expires))
	if !errors.Is(err, uploads.ErrNotFound) {
		return meta, err == nil, err
	}
	var previous []byte
	if err = s.Pool.QueryRow(ctx, `SELECT canonical_request FROM uploads WHERE organization=$1 AND request_key=$2`, org, req.Key).Scan(&previous); err != nil {
		return uploads.Meta{}, false, err
	}
	if !bytes.Equal(previous, canonical) {
		return uploads.Meta{}, false, uploads.ErrConflict
	}
	meta, err = s.getByRequestKey(ctx, org, req.Key)
	return meta, false, err
}

const uploadColumns = "id,state,sha256,byte_length,media_type,object_key,coalesce(blob_id,''),error_code,expires_at"

func (s UploadStore) getByRequestKey(ctx context.Context, org, key string) (uploads.Meta, error) {
	return s.scanUpload(s.Pool.QueryRow(ctx, `SELECT `+uploadColumns+` FROM uploads WHERE organization=$1 AND request_key=$2`, org, key))
}

func (s UploadStore) Get(ctx context.Context, org, id string) (uploads.Meta, error) {
	return s.scanUpload(s.Pool.QueryRow(ctx, `SELECT `+uploadColumns+` FROM uploads WHERE organization=$1 AND id=$2`, org, id))
}

func (s UploadStore) scanUpload(row pgx.Row) (uploads.Meta, error) {
	var m uploads.Meta
	err := row.Scan(&m.ID, &m.State, &m.SHA256, &m.SizeBytes, &m.MediaType, &m.ObjectKey, &m.BlobID, &m.ErrorCode, &m.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, uploads.ErrNotFound
	}
	return m, err
}

// SetState never leaves a terminal state: a slower concurrent Confirm, or one
// whose caller was cancelled, cannot turn a verified session back.
func (s UploadStore) SetState(ctx context.Context, org, id, state, code string) (uploads.Meta, error) {
	meta, err := s.scanUpload(s.Pool.QueryRow(ctx, `UPDATE uploads SET state=$3,error_code=$4
		WHERE organization=$1 AND id=$2 AND state IN ('awaiting_upload','verifying') RETURNING `+uploadColumns, org, id, state, code))
	if errors.Is(err, uploads.ErrNotFound) {
		return s.Get(ctx, org, id)
	}
	return meta, err
}

// SaveVerified publishes the Blob and settles its session in one commit. Lock
// the session before publishing to honor a concurrent rejection or expiry.
// If a different session won the Blob identity, keep its original object key.
func (s UploadStore) SaveVerified(ctx context.Context, org, id, blobID string) (uploads.Meta, error) {
	meta, err := s.scanUpload(s.Pool.QueryRow(ctx, `
		WITH pending AS (
			SELECT object_key,sha256,byte_length,media_type FROM uploads
			WHERE organization=$1 AND id=$2 AND state IN ('awaiting_upload','verifying')
			FOR UPDATE
		), published AS (
			INSERT INTO verified_blobs(organization,blob_id,object_key,sha256,byte_length,media_type)
			SELECT $1,$3,object_key,sha256,byte_length,media_type FROM pending
			ON CONFLICT (organization,blob_id) DO UPDATE SET blob_id=EXCLUDED.blob_id
			WHERE (verified_blobs.sha256,verified_blobs.byte_length,verified_blobs.media_type) =
			      (EXCLUDED.sha256,EXCLUDED.byte_length,EXCLUDED.media_type)
			RETURNING blob_id
		)
		UPDATE uploads SET state='verified',blob_id=$3,error_code=''
		WHERE organization=$1 AND id=$2 AND EXISTS (SELECT 1 FROM published)
		RETURNING `+uploadColumns, org, id, blobID))
	if !errors.Is(err, uploads.ErrNotFound) {
		return meta, err
	}
	meta, err = s.Get(ctx, org, id)
	if err == nil && (meta.State == "awaiting_upload" || meta.State == "verifying") {
		return uploads.Meta{}, uploads.ErrConflict
	}
	return meta, err
}

// RegisterVerified publishes a direct write without creating an upload session.
func (s UploadStore) RegisterVerified(ctx context.Context, org string, b content.VerifiedBlob) (string, error) {
	var objectKey string
	err := s.Pool.QueryRow(ctx, `
		INSERT INTO verified_blobs(organization,blob_id,object_key,sha256,byte_length,media_type)
		VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT (organization,blob_id) DO UPDATE SET blob_id=EXCLUDED.blob_id
		WHERE (verified_blobs.sha256,verified_blobs.byte_length,verified_blobs.media_type) =
		      (EXCLUDED.sha256,EXCLUDED.byte_length,EXCLUDED.media_type)
		RETURNING object_key`, org, b.ID, b.Blob.Key, b.Blob.SHA256, b.Blob.Size, b.MediaType).Scan(&objectKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", uploads.ErrConflict
	}
	return objectKey, err
}

func (s UploadStore) Blob(ctx context.Context, org, id string) (uploads.Meta, error) {
	var m uploads.Meta
	err := s.Pool.QueryRow(ctx, `SELECT blob_id,object_key,sha256,byte_length,media_type FROM verified_blobs WHERE organization=$1 AND blob_id=$2`, org, id).Scan(&m.BlobID, &m.ObjectKey, &m.SHA256, &m.SizeBytes, &m.MediaType)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, uploads.ErrNotFound
	}
	m.ID = id
	m.State = "verified"
	return m, err
}

// VerifiedBlob resolves an Organization-scoped Blob reference for ingestion.
func (s UploadStore) VerifiedBlob(ctx context.Context, org, id string) (content.VerifiedBlob, error) {
	var b content.VerifiedBlob
	err := s.Pool.QueryRow(ctx, `SELECT blob_id,object_key,sha256,byte_length,media_type FROM verified_blobs WHERE organization=$1 AND blob_id=$2`, org, id).Scan(&b.ID, &b.Blob.Key, &b.Blob.SHA256, &b.Blob.Size, &b.MediaType)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, content.ErrUnverifiedBlob
	}
	return b, err
}

// VerifiedBlobs resolves verified Blobs in one Organization-scoped query.
// Missing IDs are omitted so callers can report the original reference.
func (s UploadStore) VerifiedBlobs(ctx context.Context, org string, ids []string) (map[string]content.VerifiedBlob, error) {
	blobs := make(map[string]content.VerifiedBlob, len(ids))
	if len(ids) == 0 {
		return blobs, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT blob_id,object_key,sha256,byte_length,media_type
		FROM verified_blobs WHERE organization=$1 AND blob_id = ANY($2::text[])`, org, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b content.VerifiedBlob
		if err := rows.Scan(&b.ID, &b.Blob.Key, &b.Blob.SHA256, &b.Blob.Size, &b.MediaType); err != nil {
			return nil, err
		}
		blobs[b.ID] = b
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return blobs, nil
}

// UploadStore persists uploads state.
type UploadStore struct{ Pool *pgxpool.Pool }
