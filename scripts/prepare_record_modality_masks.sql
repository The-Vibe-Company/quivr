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

SELECT format('DROP INDEX CONCURRENTLY %s', i.indexrelid::regclass)
FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
WHERE i.indrelid='version_blob_parts'::regclass AND NOT i.indisvalid AND c.relname='version_blob_parts_catalog_audio'
\gexec
CREATE INDEX CONCURRENTLY IF NOT EXISTS version_blob_parts_catalog_audio ON version_blob_parts
 (organization,version_id) WHERE lower(media_type) LIKE 'audio/%';

-- Reclaim historical conflict entries belonging to dead, uncovered Versions
-- in bounded keyset batches after trigger installation has committed so a
-- large conflict table never holds long locks or aborts the trigger update.
DO $$
DECLARE
 started boolean := false;
 last_org text := '';
 last_ver text := '';
 orgs text[];
 vers text[];
 key bigint;
 scanned int;
BEGIN
 LOOP
  SET LOCAL lock_timeout = '2s';
  SET LOCAL statement_timeout = '5s';
  SELECT array_agg(organization ORDER BY organization,version_id),
         array_agg(version_id ORDER BY organization,version_id),
         count(*)
  INTO orgs,vers,scanned
  FROM (
   SELECT organization,version_id FROM public.record_modality_conflicts
   WHERE NOT started OR (organization,version_id)>(last_org,last_ver)
   ORDER BY organization,version_id LIMIT 500
  ) page;
  EXIT WHEN scanned = 0;
  last_org := orgs[scanned];
  last_ver := vers[scanned];
  started := true;

  -- Serialize with concurrent coverage writers in the same sorted
  -- advisory-lock order before taking the deletion statement snapshot.
  FOR key IN
   SELECT DISTINCT hashtextextended(jsonb_build_array(p.organization,p.version_id)::text,642015)
   FROM unnest(orgs,vers) AS p(organization,version_id)
   ORDER BY 1
  LOOP
   PERFORM pg_advisory_xact_lock(key);
  END LOOP;

  DELETE FROM public.record_modality_conflicts c
  USING (
   SELECT p.organization,p.version_id
   FROM unnest(orgs,vers) AS p(organization,version_id)
   WHERE NOT COALESCE((
    SELECT true FROM public.projection_coverage pc
    WHERE pc.organization=p.organization AND pc.version_id=p.version_id
    LIMIT 1
   ),false) AND NOT COALESCE((
    SELECT true FROM public.record_versions v
    JOIN public.records r ON r.organization=v.organization AND r.id=v.record_id
    WHERE v.organization=p.organization AND v.id=p.version_id
    AND NOT r.withdrawn
    AND NOT COALESCE((SELECT true FROM public.tombstones t WHERE t.organization=r.organization AND t.record_id=r.id),false)
    AND (v.id IS NOT DISTINCT FROM r.current_version_id OR v.id IS NOT DISTINCT FROM r.desired_version_id)
    LIMIT 1
   ),false)
  ) dead
  WHERE c.organization=dead.organization AND c.version_id=dead.version_id;
  COMMIT;
  EXIT WHEN scanned < 500;
 END LOOP;
END
$$;
