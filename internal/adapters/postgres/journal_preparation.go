package postgres

import (
	"context"
	"encoding/json"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
)

// Preparation is part of the caller's transaction. A savepoint lets a fresh
// journal guard discard speculative hash writes without publishing them on a
// no-op. Rolling it back also releases the journal lock, so callers must fence
// again before changing mutable state.
func prepareJournal(ctx context.Context, tx pgx.Tx, prepare func(pgx.Tx) error) (pgx.Tx, error) {
	if journalGroupOf(ctx) == nil {
		if err := lockProjectionRouting(ctx, tx); err != nil {
			return nil, err
		}
	}
	return stageWithRoutingLocked(ctx, tx, prepare)
}

// The routing fence must predate the savepoint so a rollback keeps it.
func stageWithRoutingLocked(ctx context.Context, tx pgx.Tx, prepare func(pgx.Tx) error) (pgx.Tx, error) {
	if group := journalGroupOf(ctx); group != nil {
		if group.locked {
			return nil, content.ErrInvalid
		}
		return tx, prepare(tx)
	}
	stage, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if err = prepare(stage); err != nil {
		return nil, err
	}
	return stage, nil
}

func insertPublicationBlobs(ctx context.Context, tx pgx.Tx, org string, p content.Publication, metadata versionMetadataWrite) error {
	blobs := append([]content.Blob{p.Normalized, p.Manifest}, metadata.blobs()...)
	for _, part := range p.Parts {
		blobs = append(blobs, part.Blob)
	}
	return insertContentBlobs(ctx, tx, org, blobs)
}

// Lock shared blob identities in one order across independent publications.
const insertContentBlobsSQL = `INSERT INTO content_blobs
 SELECT $1,id,key,sha,size FROM unnest($2::text[],$3::text[],$4::text[],$5::bigint[]) b(id,key,sha,size)
 ORDER BY sha COLLATE "C" ON CONFLICT DO NOTHING`

func insertContentBlobs(ctx context.Context, tx pgx.Tx, org string, blobs []content.Blob) error {
	if len(blobs) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, insertContentBlobsSQL, contentBlobInsertArgs(org, blobs)...)
	return err
}

func contentBlobInsertArgs(org string, blobs []content.Blob) []any {
	ids, keys, hashes, sizes := make([]string, 0, len(blobs)), make([]string, 0, len(blobs)), make([]string, 0, len(blobs)), make([]int64, 0, len(blobs))
	// Keep the first supplied key for each hash.
	seen := make(map[string]bool, len(blobs))
	for _, b := range blobs {
		if seen[b.SHA256] {
			continue
		}
		seen[b.SHA256] = true
		ids, keys, hashes, sizes = append(ids, content.StableID("blob", org, b.SHA256)), append(keys, b.Key), append(hashes, b.SHA256), append(sizes, b.Size)
	}
	return []any{org, ids, keys, hashes, sizes}
}

// A Version and its Parts are immutable canonical facts. Prepare them with
// their blobs, then let the fresh receipt/source guard accept the preparation
// or roll it back before any events or mutable receipt state can commit.
func insertPublicationVersion(ctx context.Context, tx pgx.Tx, w content.Work, p content.Publication, metadata versionMetadataWrite) (bool, error) {
	if err := insertPublicationBlobs(ctx, tx, w.Organization, p, metadata); err != nil {
		return false, err
	}
	var err error
	var quarantine []byte
	processing, code := "queued", ""
	if q := p.Quarantine; q != nil {
		if quarantine, err = json.Marshal(q); err != nil {
			return false, err
		}
		processing, code = "blocked", q.Code
	}
	keys, roles, blobs := make([]string, len(p.Parts)), make([]string, len(p.Parts)), make([]string, len(p.Parts))
	offsets, lengths := make([]*int64, len(p.Parts)), make([]*int64, len(p.Parts))
	for i, part := range p.Parts {
		keys[i], roles[i], blobs[i] = part.Key, part.Role, content.StableID("blob", w.Organization, part.Blob.SHA256)
		offsets[i], lengths[i] = part.Pack.Offset, part.Pack.Length
	}
	var created bool
	err = tx.QueryRow(ctx, `WITH stamp AS (SELECT clock_timestamp() AS published_at), version AS (
 INSERT INTO record_versions(organization,id,record_id,slot,digest,acceptance_order,source_position,predecessor_id,text_blob_id,manifest_blob_id,provenance,extensions,quarantined,processing,error_code,quarantine,materialized_at,quarantined_at,quarantine_stage,provenance_blob_id,extensions_blob_id,has_image_parts,image_parts_materialized_at)
 SELECT $1,$2,$3,$4,$5,$6,$7,nullif($8,''),$9,$10,$11,$12,$13,$14,$15,$16,stamp.published_at,CASE WHEN $13 THEN clock_timestamp() END,CASE WHEN $13 THEN 'normalization' END,$22,$23,CASE WHEN $24 THEN false END,stamp.published_at
 FROM stamp
 ON CONFLICT(organization,id) DO NOTHING RETURNING id
), parts AS (
 INSERT INTO version_parts(organization,version_id,part_key,role,blob_id,pack_offset,pack_length)
 SELECT $1,v.id,p.part_key,p.role,p.blob_id,p.pack_offset,p.pack_length FROM version v
 CROSS JOIN unnest($17::text[],$18::text[],$19::text[],$20::bigint[],$21::bigint[]) p(part_key,role,blob_id,pack_offset,pack_length)
) SELECT EXISTS(SELECT 1 FROM version)`, w.Organization, w.VersionID, w.RecordID, w.Slot, w.Digest, w.Order, w.Position, w.PredecessorID, content.StableID("blob", w.Organization, p.Normalized.SHA256), content.StableID("blob", w.Organization, p.Manifest.SHA256), metadata.provenance.inline, metadata.extensions.inline, p.Quarantine != nil, processing, code, quarantine, keys, roles, blobs, offsets, lengths, metadata.provenance.blobID(w.Organization), metadata.extensions.blobID(w.Organization), len(p.BlobParts) == 0).Scan(&created)
	if err == nil && created {
		err = insertVersionMedia(ctx, tx, w.Organization, w.VersionID, p)
	}
	return created, err
}

// Artifacts and generation space identities are immutable. Check those hash
// identities and insert coverage before the journal fence; eligibility,
// routing, currentness and public events still belong behind that fence.
func insertEmbeddingCoverage(ctx context.Context, tx pgx.Tx, org string, seg content.Segmentation, g content.Generation, artifacts []content.Embedding) (int64, error) {
	inserted, err := insertCompactCoverage(ctx, tx, org, seg, g, artifacts)
	if err != nil {
		return inserted, err
	}
	return inserted, markRoutingVersion(ctx, tx, org, seg.VersionID)
}

// insertRebuildEmbeddingCoverageBatch validates and records compact embedding
// coverage for a batch of Versions covered by one rebuild Operation, then
// marks observing routes and other running rebuilds without self-poisoning
// operationID's own dirty ledger.
func insertRebuildEmbeddingCoverageBatch(ctx context.Context, tx pgx.Tx, org, operationID string, versions []string, g content.Generation, artifacts []content.Embedding) (int64, error) {
	inserted, err := insertCompactCoverageBatch(ctx, tx, org, g, artifacts)
	if err != nil {
		return inserted, err
	}
	return inserted, markRoutingVersionsExcludingRebuild(ctx, tx, org, versions, operationID)
}
