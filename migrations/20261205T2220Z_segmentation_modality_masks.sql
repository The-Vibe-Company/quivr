-- One Version can have multiple segmentations. Legacy writers and existing
-- rows leave this NULL so facet refreshes can infer modality from segments.
ALTER TABLE segmentations ADD COLUMN modality_mask smallint;
