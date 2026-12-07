-- Install prepare_record_modality_masks.sql first. Run each batch with
-- psql -v organization=example -v after='' -f this-file.sql.
-- Pass next_after to the next batch, even when updated is zero. Restart
-- from '' after a NULL cursor to revisit records skipped by a writer.
\set ON_ERROR_STOP on
BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL statement_timeout = '5s';

WITH batch AS MATERIALIZED (
 SELECT id,current_version_id FROM records
 WHERE organization=:'organization' AND id>:'after' AND current_modality_mask IS NULL
 AND current_version_id IS NOT NULL
 ORDER BY id LIMIT 1000 FOR NO KEY UPDATE SKIP LOCKED
), masks AS MATERIALIZED (
 SELECT id,record_catalog_modality_mask(:'organization',current_version_id) AS mask FROM batch
), updated AS (
 UPDATE records r SET current_modality_mask=m.mask FROM masks m
 WHERE (r.organization,r.id)=(:'organization',m.id)
 AND r.current_modality_mask IS DISTINCT FROM m.mask
 RETURNING r.id
)
SELECT (SELECT count(*) FROM updated) AS updated,max(id) AS next_after FROM batch;

COMMIT;
