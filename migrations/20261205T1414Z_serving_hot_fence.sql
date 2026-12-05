-- serving_hot_fence
-- Expand only: keep the previous binary compatible. See docs/agents/migrations.md.

ALTER TABLE records SET (autovacuum_vacuum_insert_scale_factor = 0.01);
ALTER TABLE record_versions SET (autovacuum_vacuum_insert_scale_factor = 0.01);
ALTER TABLE segmentations SET (autovacuum_vacuum_insert_scale_factor = 0.01);
ALTER TABLE segments SET (autovacuum_vacuum_insert_scale_factor = 0.01);
