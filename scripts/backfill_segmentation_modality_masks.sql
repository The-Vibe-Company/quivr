-- Run one batch with psql -v organization=example -v after='' -f this-file.sql.
-- Pass the returned next_after as after for the next batch. A NULL cursor
-- ends the pass. Restart at '' to revisit rows skipped under a writer's lock.
-- Before running, confirm the managed segments_by_segmentation index is valid.
-- Each batch relies on it for the per-segmentation lookup within the timeout.
\set ON_ERROR_STOP on
BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL statement_timeout = '5s';

WITH batch AS MATERIALIZED (
 SELECT organization,id FROM segmentations
 WHERE organization=:'organization' AND id>:'after' AND modality_mask IS NULL
 ORDER BY id LIMIT 1000 FOR NO KEY UPDATE SKIP LOCKED
), updated AS (
 UPDATE segmentations s SET modality_mask=COALESCE((
  SELECT bit_or((CASE COALESCE(NULLIF(sg.derivation->>'modality',''),
   CASE WHEN sg.derivation->'region' IS NOT NULL AND sg.derivation->'region'<>'null'::jsonb
        THEN 'image' ELSE 'text' END)
   WHEN 'text' THEN 1 WHEN 'image' THEN 2 WHEN 'audio' THEN 4 WHEN 'video' THEN 8 ELSE 0 END)::smallint)
  FROM segments sg WHERE (sg.organization,sg.segmentation_id)=(s.organization,s.id)
 ),0)
 FROM batch WHERE (s.organization,s.id)=(batch.organization,batch.id)
 RETURNING s.id
)
SELECT count(*) AS updated,max(id) AS next_after FROM updated;

COMMIT;
