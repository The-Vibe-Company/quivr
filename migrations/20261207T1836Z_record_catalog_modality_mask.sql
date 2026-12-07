-- NULL leaves modality membership to the current routed segmentation.
-- Install the online catalog indexes and maintenance before backfilling.
ALTER TABLE records ADD COLUMN current_modality_mask smallint;

-- Coverage may be prepared before the journal fence or while holding a
-- shared Record lock. Record ambiguity without locking that parent row.
CREATE TABLE record_modality_conflicts (
 organization text NOT NULL,
 version_id text NOT NULL,
 record_id text NOT NULL,
 PRIMARY KEY (organization,version_id)
);
