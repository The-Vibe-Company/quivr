-- Run with psql as the schema owner after applying the record modality mask
-- and coverage batch expansions. Previous binaries maintain the cache through
-- these triggers during rolling upgrades. Rerun on existing installs to
-- replace the coverage triggers. Fresh installs start with NULL masks; run
-- this before backfill_record_modality_masks.sql.
\set ON_ERROR_STOP on
\ir record_catalog_modality_sync.sql

-- Build outside the migration transaction so a populated catalog remains
-- writable. Discard any invalid entries left by a canceled concurrent build.
SELECT format('DROP INDEX CONCURRENTLY %s', i.indexrelid::regclass)
FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
WHERE i.indrelid='records'::regclass AND NOT i.indisvalid AND c.relname IN (
 'records_catalog_text_id','records_catalog_text_accepted',
 'records_catalog_image_id','records_catalog_image_accepted',
 'records_catalog_audio_id','records_catalog_audio_accepted',
 'records_catalog_video_id','records_catalog_video_accepted',
 'records_catalog_modality_pending_id','records_catalog_modality_pending_accepted'
)
\gexec

CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_text_id ON records
 (organization,corpus_id,id COLLATE "C") INCLUDE (current_version_id)
 WHERE (current_modality_mask & 1) <> 0;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_text_accepted ON records
 (organization,corpus_id,(coalesce(current_accepted_at,'-infinity'::timestamptz)) DESC,id COLLATE "C" DESC)
 INCLUDE (current_version_id) WHERE (current_modality_mask & 1) <> 0;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_image_id ON records
 (organization,corpus_id,id COLLATE "C") INCLUDE (current_version_id)
 WHERE (current_modality_mask & 2) <> 0;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_image_accepted ON records
 (organization,corpus_id,(coalesce(current_accepted_at,'-infinity'::timestamptz)) DESC,id COLLATE "C" DESC)
 INCLUDE (current_version_id) WHERE (current_modality_mask & 2) <> 0;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_audio_id ON records
 (organization,corpus_id,id COLLATE "C") INCLUDE (current_version_id)
 WHERE (current_modality_mask & 4) <> 0;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_audio_accepted ON records
 (organization,corpus_id,(coalesce(current_accepted_at,'-infinity'::timestamptz)) DESC,id COLLATE "C" DESC)
 INCLUDE (current_version_id) WHERE (current_modality_mask & 4) <> 0;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_video_id ON records
 (organization,corpus_id,id COLLATE "C") INCLUDE (current_version_id)
 WHERE (current_modality_mask & 8) <> 0;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_video_accepted ON records
 (organization,corpus_id,(coalesce(current_accepted_at,'-infinity'::timestamptz)) DESC,id COLLATE "C" DESC)
 INCLUDE (current_version_id) WHERE (current_modality_mask & 8) <> 0;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_modality_pending_id ON records
 (organization,corpus_id,id COLLATE "C") WHERE current_modality_mask IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS records_catalog_modality_pending_accepted ON records
 (organization,corpus_id,(coalesce(current_accepted_at,'-infinity'::timestamptz)) DESC,id COLLATE "C" DESC)
 WHERE current_modality_mask IS NULL;
