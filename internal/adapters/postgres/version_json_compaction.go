package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

var ErrVersionMetadataCompactionDisabled = errors.New("version metadata compaction is disabled")

// VersionMetadataCompactor visits the Version primary key in bounded pages.
// Each successful page commits its references and resume position together.
// It also gives a Version compacted before inline stubs existed (extensions
// '{}' with an extensions_blob_id) its versionMetadataStub, read from the
// object it already references. That repair is best effort: an object it
// cannot read or a Version that changed leaves the Version as it was, and
// search keeps reading the object for it.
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
	var organization, after string
	err := s.Pool.QueryRow(ctx, `SELECT organization,version_id FROM version_metadata_compaction
 WHERE singleton AND enabled`).Scan(&organization, &after)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrVersionMetadataCompactionDisabled
	}
	if err != nil {
		return 0, err
	}
	// A row is either uncompacted (extensions_blob_id IS NULL) or, with an empty
	// inline object, a stub repair candidate: the two never overlap, and a row
	// that already carries a stub matches neither.
	rows, err := s.Pool.Query(ctx, `SELECT v.organization,v.id,
 CASE WHEN v.provenance_blob_id IS NULL AND octet_length(v.provenance::text) BETWEEN $3 AND $4 THEN v.provenance::text END,
 CASE WHEN v.extensions_blob_id IS NULL AND octet_length(v.extensions::text) BETWEEN $3 AND $4 THEN v.extensions::text END,
 CASE WHEN v.extensions_blob_id IS NOT NULL AND v.extensions='{}'::jsonb THEN v.extensions_blob_id END,
 xb.object_key,xb.sha256,xb.byte_length
 FROM record_versions v
 LEFT JOIN content_blobs xb ON v.extensions_blob_id IS NOT NULL AND v.extensions='{}'::jsonb
  AND (xb.organization,xb.blob_id)=(v.organization,v.extensions_blob_id)
 WHERE (v.organization,v.id)>($1,$2) ORDER BY v.organization,v.id LIMIT $5`,
		organization, after, versionMetadataInlineBytes+1, maxVersionMetadataBlobBytes, limit)
	if err != nil {
		return 0, err
	}
	// stubRead is the object of a compacted Version that has no stub. stub
	// stays nil unless the object is readable and yields one.
	type stubRead struct {
		blob content.Blob
		stub []byte
	}
	type candidate struct {
		org, id  string
		metadata versionMetadataWrite
		// repairID names the extensions object of a Version to repair; repair
		// is its read, shared by every Version of the page that references it.
		repairID string
		repairAt content.Blob
		repair   *stubRead
		// stub replaces '{}' when this pass offloads the extensions.
		stub []byte
	}
	candidates, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
		var c candidate
		var blobID, key, sha *string
		var size *int64
		err := r.Scan(&c.org, &c.id, &c.metadata.provenance.inline, &c.metadata.extensions.inline, &blobID, &key, &sha, &size)
		// A missing catalog row or an oversized object is not repaired.
		if err == nil && blobID != nil && key != nil && sha != nil && size != nil && *size > 0 && *size <= maxVersionMetadataBlobBytes {
			c.repairID, c.repairAt = *blobID, content.Blob{Key: *key, SHA256: *sha, Size: *size}
		}
		return c, err
	})
	if err != nil {
		return 0, err
	}
	// JSONB emitted the canonical spelling in the page read. Compact it and
	// prove each distinct object before acquiring the checkpoint row lock.
	// Scheduling each upload as we go bounds the number of compacted buffers.
	const concurrentObjects = 16
	group, uploadCtx := errgroup.WithContext(ctx)
	group.SetLimit(concurrentObjects)
	objects := make(map[string]*content.Blob)
	reads := make(map[string]*stubRead) // by organization and blob_id
	for i := range candidates {
		if uploadCtx.Err() != nil {
			break
		}
		c := &candidates[i]
		org := c.org
		if c.repairID != "" && s.Blobs != nil {
			key := org + "\x00" + c.repairID
			read := reads[key]
			if read == nil {
				read = &stubRead{blob: c.repairAt}
				reads[key] = read
				group.Go(func() error {
					if err := uploadCtx.Err(); err != nil {
						return err
					}
					// Best effort: an unreadable or malformed object leaves
					// its Versions as they are, and search keeps reading it.
					if raw, err := s.Blobs.Read(uploadCtx, read.blob); err == nil {
						var canonical bytes.Buffer
						if json.Compact(&canonical, raw) == nil {
							read.stub = versionMetadataStub(canonical.Bytes())
						}
					}
					return nil
				})
			}
			c.repair = read
		}
		for j, field := range []*versionMetadataField{&c.metadata.provenance, &c.metadata.extensions} {
			raw, err := compactVersionMetadata(field.inline)
			if err != nil {
				cancel()
				_ = group.Wait()
				return 0, err
			}
			if raw == nil {
				field.inline = nil // only offloaded fields need an optimistic JSONB guard
				continue
			}
			if j == 1 {
				c.stub = versionMetadataStub(raw)
			}
			sha := content.Hash(raw)
			id := content.StableID("blob", org, sha)
			blob := objects[id]
			if blob == nil {
				blob = new(content.Blob)
				objects[id] = blob
				group.Go(func() error {
					if err := uploadCtx.Err(); err != nil {
						return err
					}
					var err error
					*blob, err = storeVersionMetadataBlob(uploadCtx, s.Pool, s.Blobs, org, id, sha, raw)
					return err
				})
			}
			field.blob = blob
		}
	}
	if err := group.Wait(); err != nil {
		return 0, err
	}
	// Until the page commits its catalog rows, new objects can be uncataloged.
	// A retry of the same bytes reuses the immutable key. A changed or abandoned
	// page may leave that key uncataloged. Deleting it here would race other
	// compactions or publications that can commit a reference to the same key.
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
	var currentOrg, currentAfter string
	err = tx.QueryRow(ctx, `SELECT organization,version_id FROM version_metadata_compaction
 WHERE singleton AND enabled FOR UPDATE`).Scan(&currentOrg, &currentAfter)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrVersionMetadataCompactionDisabled
	}
	if err != nil {
		return 0, err
	}
	if currentOrg != organization || currentAfter != after {
		return 0, fmt.Errorf("version metadata checkpoint changed during compaction: %w", content.ErrConflict)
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
		if c.repair != nil && c.repair.stub != nil {
			// The object is immutable and the guard names it, so only a Version
			// still pointing at it with no stub gains one. Losing the race to
			// a republish or an earlier repair is not a conflict.
			writes.Queue(`UPDATE record_versions SET extensions=$4::jsonb
 WHERE organization=$1 AND id=$2 AND extensions_blob_id=$3 AND extensions='{}'::jsonb`,
				c.org, c.id, c.repairID, c.repair.stub)
		}
		provenanceID, extensionsID := c.metadata.provenance.blobID(c.org), c.metadata.extensions.blobID(c.org)
		if provenanceID == nil && extensionsID == nil {
			continue
		}
		stub := c.stub
		if stub == nil {
			stub = []byte("{}")
		}
		writes.Queue(`UPDATE record_versions SET
 provenance=CASE WHEN $3::text IS NOT NULL THEN '{}'::jsonb ELSE provenance END,
 extensions=CASE WHEN $4::text IS NOT NULL THEN $7::jsonb ELSE extensions END,
 provenance_blob_id=coalesce($3,provenance_blob_id),
 extensions_blob_id=coalesce($4,extensions_blob_id)
 WHERE organization=$1 AND id=$2
 AND ($3::text IS NULL OR (provenance_blob_id IS NULL AND provenance=$5::jsonb))
 AND ($4::text IS NULL OR (extensions_blob_id IS NULL AND extensions=$6::jsonb))`,
			c.org, c.id, provenanceID, extensionsID, c.metadata.provenance.inline, c.metadata.extensions.inline, stub).Exec(func(tag pgconn.CommandTag) error {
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
