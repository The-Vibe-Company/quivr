package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrVersionMetadataCompactionDisabled = errors.New("version metadata compaction is disabled")

// VersionMetadataCompactor visits the Version primary key in bounded pages.
// Each successful page commits its references and resume position together.
type VersionMetadataCompactor struct {
	Pool  *pgxpool.Pool
	Blobs content.Blobs
}

// CompactBatch returns the number of Versions visited. Zero means the pass
// finished and the checkpoint was reset for a future pass.
func (s VersionMetadataCompactor) CompactBatch(parent context.Context, limit int) (int, error) {
	if limit < 1 || limit > 100 {
		return 0, content.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout='250ms'; SET LOCAL statement_timeout='5s'`); err != nil {
		return 0, err
	}
	var organization, after string
	err = tx.QueryRow(ctx, `SELECT organization,version_id FROM version_metadata_compaction
 WHERE singleton AND enabled FOR UPDATE`).Scan(&organization, &after)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrVersionMetadataCompactionDisabled
	}
	if err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, `SELECT organization,id,
 CASE WHEN provenance_blob_id IS NULL AND octet_length(provenance::text) BETWEEN $3 AND $4 THEN provenance::text END,
 CASE WHEN extensions_blob_id IS NULL AND octet_length(extensions::text) BETWEEN $3 AND $4 THEN extensions::text END
 FROM record_versions WHERE (organization,id)>($1,$2) ORDER BY organization,id LIMIT $5`,
		organization, after, versionMetadataInlineBytes+1, maxVersionMetadataBlobBytes, limit)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		org, id                string
		provenance, extensions []byte
		metadata               versionMetadataWrite
	}
	candidates, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
		var c candidate
		err := r.Scan(&c.org, &c.id, &c.provenance, &c.extensions)
		return c, err
	})
	if err != nil {
		return 0, err
	}
	// Reuse objects for equal bytes across this page. A failed transaction
	// can leave an immutable object, and retrying Put is safe for its SHA-256.
	pending := map[string]content.Blob{}
	for i := range candidates {
		c := &candidates[i]
		c.metadata, err = offloadVersionMetadata(ctx, tx, s.Blobs, c.org, c.provenance, c.extensions, pending)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, err
		}
	}
	// Candidates are already ordered by Organization. Acquire catalog rows in
	// the same hash order as publication before updating any Version tuples.
	for start := 0; start < len(candidates); {
		end := start
		org := candidates[start].org
		var blobs []content.Blob
		for end < len(candidates) && candidates[end].org == org {
			blobs = append(blobs, candidates[end].metadata.blobs()...)
			end++
		}
		if err = insertContentBlobs(ctx, tx, org, blobs); err != nil {
			return 0, err
		}
		start = end
	}
	organization, after = "", ""
	writes := &pgx.Batch{}
	for _, c := range candidates {
		organization, after = c.org, c.id
		provenanceID, extensionsID := c.metadata.provenance.blobID(c.org), c.metadata.extensions.blobID(c.org)
		if provenanceID == nil && extensionsID == nil {
			continue
		}
		writes.Queue(`UPDATE record_versions SET
 provenance=CASE WHEN $3::text IS NOT NULL THEN '{}'::jsonb ELSE provenance END,
 extensions=CASE WHEN $4::text IS NOT NULL THEN '{}'::jsonb ELSE extensions END,
 provenance_blob_id=coalesce($3,provenance_blob_id),
 extensions_blob_id=coalesce($4,extensions_blob_id)
 WHERE organization=$1 AND id=$2
 AND ($3::text IS NULL OR (provenance_blob_id IS NULL AND provenance=$5::jsonb))
 AND ($4::text IS NULL OR (extensions_blob_id IS NULL AND extensions=$6::jsonb))`,
			c.org, c.id, provenanceID, extensionsID, c.provenance, c.extensions).Exec(func(tag pgconn.CommandTag) error {
			if tag.RowsAffected() != 1 {
				// Retry a concurrent republish from the last committed cursor.
				return fmt.Errorf("version metadata changed during compaction: %w", content.ErrConflict)
			}
			return nil
		})
	}
	writes.Queue(`UPDATE version_metadata_compaction SET organization=$1,version_id=$2 WHERE singleton`, organization, after)
	if err = tx.SendBatch(ctx, writes).Close(); err != nil {
		return 0, err
	}
	return len(candidates), tx.Commit(ctx)
}
