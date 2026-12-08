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

-- Reclaim historical conflict entries belonging to dead, uncovered Versions
-- in bounded keyset batches after trigger installation has committed so a
-- large conflict table never holds long locks or aborts the trigger update.
DO $$
DECLARE
 started boolean := false;
 last_org text := '';
 last_ver text := '';
 scanned int;
BEGIN
 LOOP
  SET LOCAL lock_timeout = '2s';
  SET LOCAL statement_timeout = '5s';
  WITH page AS MATERIALIZED (
   SELECT organization,version_id FROM public.record_modality_conflicts
   WHERE NOT started OR (organization,version_id)>(last_org,last_ver)
   ORDER BY organization,version_id LIMIT 5000
  ), dead AS (
   SELECT c.organization,c.version_id FROM page c
   WHERE NOT COALESCE((
    SELECT true FROM public.projection_coverage pc
    WHERE pc.organization=c.organization AND pc.version_id=c.version_id
    LIMIT 1
   ),false) AND NOT COALESCE((
    SELECT true FROM public.record_versions v
    JOIN public.records r ON r.organization=v.organization AND r.id=v.record_id
    WHERE v.organization=c.organization AND v.id=c.version_id
    AND NOT r.withdrawn
    AND NOT COALESCE((SELECT true FROM public.tombstones t WHERE t.organization=r.organization AND t.record_id=r.id),false)
    AND (v.id IS NOT DISTINCT FROM r.current_version_id OR v.id IS NOT DISTINCT FROM r.desired_version_id)
    LIMIT 1
   ),false)
  ), removed AS (
   DELETE FROM public.record_modality_conflicts c USING dead d
   WHERE c.organization=d.organization AND c.version_id=d.version_id
  )
  SELECT count(*),
   (SELECT organization FROM page ORDER BY organization DESC,version_id DESC LIMIT 1),
   (SELECT version_id FROM page ORDER BY organization DESC,version_id DESC LIMIT 1)
  INTO scanned,last_org,last_ver FROM page;
  started := true;
  COMMIT;
  EXIT WHEN scanned < 5000;
 END LOOP;
END
$$;
