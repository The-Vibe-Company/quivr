-- One batch per writer transaction, drained by the deferred modality trigger.
CREATE TABLE record_modality_coverage_batches (
 transaction_id xid8 PRIMARY KEY,
 changes jsonb NOT NULL
);
