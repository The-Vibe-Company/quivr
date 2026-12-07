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
 record text;
 current_version text;
 mask smallint;
BEGIN
 IF TG_OP='UPDATE' AND NEW.segmentation_id IS NOT DISTINCT FROM OLD.segmentation_id THEN
  RETURN NULL;
 END IF;
 org := COALESCE(NEW.organization,OLD.organization);
 version := COALESCE(NEW.version_id,OLD.version_id);
 -- Serialize with current-pointer publication and backfill, even when
 -- coverage is being installed for a version that is not yet current.
 SELECT r.id,r.current_version_id INTO record,current_version
 FROM record_versions v JOIN records r ON (r.organization,r.id)=(v.organization,v.record_id)
 WHERE (v.organization,v.id)=(org,version) FOR NO KEY UPDATE OF r;
 IF current_version=version THEN
  IF current_setting('transaction_isolation')='read committed' THEN
   mask := record_catalog_modality_mask(org,version);
  END IF;
  UPDATE records r SET current_modality_mask=mask
  WHERE (r.organization,r.id)=(org,record) AND r.current_modality_mask IS DISTINCT FROM mask;
 END IF;
 RETURN NULL;
END
$$;

CREATE OR REPLACE TRIGGER record_catalog_modality_current
 BEFORE INSERT OR UPDATE OF current_version_id ON records
 FOR EACH ROW EXECUTE FUNCTION record_catalog_modality_on_current();
CREATE OR REPLACE TRIGGER record_catalog_modality_coverage
 AFTER INSERT OR DELETE OR UPDATE OF segmentation_id ON projection_coverage
 FOR EACH ROW EXECUTE FUNCTION record_catalog_modality_on_coverage();
COMMIT;
