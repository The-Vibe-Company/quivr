BEGIN;
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '5s';

-- A mask is reusable across route and owner changes only if all coverage for
-- this version names one segmentation. Ambiguous versions use routed reads.
-- Segments are immutable once coverage is published. A later header backfill
-- infers the same bits from those segments.
CREATE OR REPLACE FUNCTION record_catalog_modality_mask(org text, version text)
RETURNS smallint LANGUAGE sql AS $$
 SELECT COALESCE(header.modality_mask,(
  SELECT COALESCE(bit_or((CASE COALESCE(NULLIF(sg.derivation->>'modality',''),
   CASE WHEN sg.derivation->'region' IS NOT NULL AND sg.derivation->'region'<>'null'::jsonb
        THEN 'image' ELSE 'text' END)
   WHEN 'text' THEN 1 WHEN 'image' THEN 2 WHEN 'audio' THEN 4 WHEN 'video' THEN 8 ELSE 0 END)::smallint),0)
  FROM segments sg WHERE (sg.organization,sg.segmentation_id)=(header.organization,header.id)
 ))
 FROM (
  SELECT min(segmentation_id) AS id FROM (
   SELECT DISTINCT pc.segmentation_id FROM projection_coverage pc
   WHERE (pc.organization,pc.version_id)=(org,version) LIMIT 2
  ) covering HAVING count(*)=1
 ) candidate JOIN segmentations header ON (header.organization,header.id)=(org,candidate.id)
 WHERE NOT EXISTS(SELECT FROM record_modality_conflicts c WHERE (c.organization,c.version_id)=(org,version))
$$;

CREATE OR REPLACE FUNCTION record_catalog_modality_on_current() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' AND NEW.current_version_id IS NOT DISTINCT FROM OLD.current_version_id THEN
  RETURN NEW;
 END IF;
 NEW.current_modality_mask := NULL;
 IF NEW.current_version_id IS NOT NULL AND current_setting('transaction_isolation')='read committed' THEN
  NEW.current_modality_mask := record_catalog_modality_mask(NEW.organization,NEW.current_version_id);
 END IF;
 RETURN NEW;
END
$$;

CREATE OR REPLACE FUNCTION record_catalog_modality_on_coverage() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 org text;
 version text;
BEGIN
 IF TG_OP='UPDATE'
 AND (NEW.organization,NEW.version_id,NEW.segmentation_id) IS NOT DISTINCT FROM
     (OLD.organization,OLD.version_id,OLD.segmentation_id) THEN
  RETURN NULL;
 END IF;
 org := COALESCE(NEW.organization,OLD.organization);
 version := COALESCE(NEW.version_id,OLD.version_id);
 -- Run after the writer has finished its guarded work, including any
 -- legacy journal acquisition. Never upgrade a shared Record lock.
 -- Committing coverage writes for an Organization serialize so simultaneous
 -- inserts of two different segmentations cannot both certify uniqueness.
 PERFORM pg_advisory_xact_lock(hashtextextended(org,642015));
 IF current_setting('transaction_isolation')<>'read committed' OR TG_OP='UPDATE'
 OR (TG_OP='INSERT' AND EXISTS (
  SELECT FROM projection_coverage pc WHERE (pc.organization,pc.version_id)=(org,version)
  AND pc.segmentation_id<>NEW.segmentation_id
 )) OR (TG_OP='DELETE' AND NOT EXISTS (
  SELECT FROM projection_coverage pc WHERE (pc.organization,pc.version_id)=(org,version)
  AND pc.segmentation_id=OLD.segmentation_id
 )) THEN
  INSERT INTO record_modality_conflicts(organization,version_id,record_id)
  SELECT v.organization,v.id,v.record_id FROM record_versions v
  WHERE (v.organization,v.id)=(org,version)
  ON CONFLICT DO NOTHING;
 END IF;
 RETURN NULL;
END
$$;

CREATE OR REPLACE TRIGGER record_catalog_modality_current
 BEFORE INSERT OR UPDATE OF current_version_id ON records
 FOR EACH ROW EXECUTE FUNCTION record_catalog_modality_on_current();
DROP TRIGGER IF EXISTS record_catalog_modality_coverage ON projection_coverage;
CREATE CONSTRAINT TRIGGER record_catalog_modality_coverage
 AFTER INSERT OR DELETE OR UPDATE OF segmentation_id ON projection_coverage
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION record_catalog_modality_on_coverage();
COMMIT;
