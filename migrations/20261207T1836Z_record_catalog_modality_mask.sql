-- NULL leaves modality membership to the current routed segmentation.
-- Install the online catalog indexes and maintenance before backfilling.
ALTER TABLE records ADD COLUMN current_modality_mask smallint;
