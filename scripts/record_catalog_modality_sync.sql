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

-- Transition tables let COPY and bulk inserts/deletes stage a whole statement
-- once. Append batches so staging work stays linear across statements.
CREATE OR REPLACE FUNCTION record_catalog_modality_stage_coverage() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
 batch jsonb;
BEGIN
 CASE TG_OP
 WHEN 'INSERT' THEN
  SELECT jsonb_agg(to_jsonb(change)) INTO batch FROM (
   SELECT DISTINCT organization,version_id,segmentation_id,'insert' AS operation FROM new_coverage
  ) change;
 WHEN 'DELETE' THEN
  SELECT jsonb_agg(to_jsonb(change)) INTO batch FROM (
   SELECT DISTINCT organization,version_id,segmentation_id,'delete' AS operation FROM old_coverage
  ) change;
 WHEN 'UPDATE' THEN
  -- Only changes to the Version or its segmentation reach this row trigger.
  SELECT jsonb_agg(to_jsonb(change)) INTO batch FROM (
   SELECT DISTINCT organization,version_id,'invalidate' AS operation
   FROM (VALUES (OLD.organization,OLD.version_id),(NEW.organization,NEW.version_id)) AS keys(organization,version_id)
  ) change;
 WHEN 'TRUNCATE' THEN
  -- TRUNCATE already excludes concurrent coverage writers. Invalidate the
  -- covered Versions without taking one advisory lock per table row.
  INSERT INTO public.record_modality_conflicts(organization,version_id)
  SELECT DISTINCT organization,version_id FROM public.projection_coverage
  ON CONFLICT DO NOTHING;
 END CASE;
 IF batch IS NOT NULL THEN
  INSERT INTO public.record_modality_coverage_batches(transaction_id,changes)
  VALUES (pg_current_xact_id(),batch);
 END IF;
 RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION record_catalog_modality_on_coverage() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
 batches jsonb[];
 key bigint;
BEGIN
 -- The first deferred event drains all statements for this transaction.
 WITH drained AS (
  DELETE FROM public.record_modality_coverage_batches
  WHERE transaction_id=NEW.transaction_id RETURNING changes
 )
 SELECT array_agg(changes) INTO batches FROM drained;
 IF batches IS NULL THEN
  RETURN NULL;
 END IF;

 -- Wait only after the writer's guarded work, including legacy journal
 -- acquisition. Sort the actual lock IDs to account for hash collisions.
 FOR key IN
  SELECT DISTINCT hashtextextended(jsonb_build_array(organization,version_id)::text,642015)
  FROM unnest(batches) AS batch CROSS JOIN LATERAL jsonb_to_recordset(batch) AS change(organization text,version_id text)
  ORDER BY 1
 LOOP
  PERFORM pg_advisory_xact_lock(key);
 END LOOP;

 -- At READ COMMITTED this statement sees mutations committed by writers
 -- that held an overlapping lock. A fixed snapshot must invalidate the mask.
 -- Dead Versions (withdrawn, tombstoned, or neither current nor desired) can
 -- never be served again (ADR 0003), so purging their coverage must not
 -- accumulate permanent conflict keys that trip the dense-scan threshold.
 -- Point-lookup subqueries (COALESCE + LIMIT 1) keep PostgreSQL on primary-key
 -- probes instead of decorrelating into full-table anti-joins.
 INSERT INTO public.record_modality_conflicts(organization,version_id)
 SELECT DISTINCT change.organization,change.version_id
 FROM unnest(batches) AS batch CROSS JOIN LATERAL jsonb_to_recordset(batch) AS change(organization text,version_id text,segmentation_id text,operation text)
 WHERE current_setting('transaction_isolation')<>'read committed'
 OR change.operation='invalidate'
 OR (change.operation='insert' AND COALESCE((
  SELECT true FROM public.projection_coverage pc
  WHERE pc.organization=change.organization AND pc.version_id=change.version_id
  AND pc.segmentation_id<>change.segmentation_id
  LIMIT 1
 ),false)) OR (change.operation='delete' AND NOT COALESCE((
  SELECT true FROM public.projection_coverage pc
  WHERE pc.organization=change.organization AND pc.version_id=change.version_id
  AND pc.segmentation_id=change.segmentation_id
  LIMIT 1
 ),false) AND COALESCE((
  SELECT true FROM public.record_versions v
  JOIN public.records r ON r.organization=v.organization AND r.id=v.record_id
  WHERE v.organization=change.organization AND v.id=change.version_id
  AND NOT r.withdrawn
  AND NOT COALESCE((SELECT true FROM public.tombstones t WHERE t.organization=r.organization AND t.record_id=r.id),false)
  AND (v.id IS NOT DISTINCT FROM r.current_version_id OR v.id IS NOT DISTINCT FROM r.desired_version_id)
  LIMIT 1
 ),false))
 ON CONFLICT DO NOTHING;

 -- Reclaim any historical conflict entry once a dead Version loses its last
 -- coverage row. MVCC preserves prior entries for older read snapshots.
 DELETE FROM public.record_modality_conflicts c
 USING (
  SELECT DISTINCT change.organization,change.version_id
  FROM unnest(batches) AS batch CROSS JOIN LATERAL jsonb_to_recordset(batch) AS change(organization text,version_id text,segmentation_id text,operation text)
  WHERE current_setting('transaction_isolation')='read committed'
  AND change.operation='delete'
  AND NOT COALESCE((
   SELECT true FROM public.projection_coverage pc
   WHERE pc.organization=change.organization AND pc.version_id=change.version_id
   LIMIT 1
  ),false) AND NOT COALESCE((
   SELECT true FROM public.record_versions v
   JOIN public.records r ON r.organization=v.organization AND r.id=v.record_id
   WHERE v.organization=change.organization AND v.id=change.version_id
   AND NOT r.withdrawn
   AND NOT COALESCE((SELECT true FROM public.tombstones t WHERE t.organization=r.organization AND t.record_id=r.id),false)
   AND (v.id IS NOT DISTINCT FROM r.current_version_id OR v.id IS NOT DISTINCT FROM r.desired_version_id)
   LIMIT 1
  ),false)
 ) dead
 WHERE c.organization=dead.organization AND c.version_id=dead.version_id;
 RETURN NULL;
END
$$;

-- Writers can fire these triggers without access to the batch table.
REVOKE EXECUTE ON FUNCTION record_catalog_modality_stage_coverage() FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION record_catalog_modality_on_coverage() FROM PUBLIC;

CREATE OR REPLACE TRIGGER record_catalog_modality_current
 BEFORE INSERT OR UPDATE OF current_version_id ON records
 FOR EACH ROW EXECUTE FUNCTION record_catalog_modality_on_current();
DROP TRIGGER IF EXISTS record_catalog_modality_coverage ON projection_coverage;
DROP TRIGGER IF EXISTS record_catalog_modality_collect_coverage ON projection_coverage;
CREATE OR REPLACE TRIGGER record_catalog_modality_collect_insert
 AFTER INSERT ON projection_coverage REFERENCING NEW TABLE AS new_coverage
 FOR EACH STATEMENT EXECUTE FUNCTION record_catalog_modality_stage_coverage();
CREATE OR REPLACE TRIGGER record_catalog_modality_collect_delete
 AFTER DELETE ON projection_coverage REFERENCING OLD TABLE AS old_coverage
 FOR EACH STATEMENT EXECUTE FUNCTION record_catalog_modality_stage_coverage();
CREATE OR REPLACE TRIGGER record_catalog_modality_collect_update
 AFTER UPDATE OF organization,version_id,segmentation_id ON projection_coverage
 FOR EACH ROW WHEN ((OLD.organization,OLD.version_id,OLD.segmentation_id)
  IS DISTINCT FROM (NEW.organization,NEW.version_id,NEW.segmentation_id))
 EXECUTE FUNCTION record_catalog_modality_stage_coverage();
CREATE OR REPLACE TRIGGER record_catalog_modality_collect_truncate
 BEFORE TRUNCATE ON projection_coverage
 FOR EACH STATEMENT EXECUTE FUNCTION record_catalog_modality_stage_coverage();
DROP TRIGGER IF EXISTS record_catalog_modality_coverage ON record_modality_coverage_batches;
CREATE CONSTRAINT TRIGGER record_catalog_modality_coverage
 AFTER INSERT ON record_modality_coverage_batches
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION record_catalog_modality_on_coverage();

-- Reclaim historical conflict entries belonging to dead, uncovered Versions
-- accumulated before this trigger update. Live or covered Versions stay marked.
DELETE FROM public.record_modality_conflicts c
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
),false);
COMMIT;
