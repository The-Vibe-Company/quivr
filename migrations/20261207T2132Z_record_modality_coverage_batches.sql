-- The deferred modality trigger drains every batch from its transaction.
CREATE TABLE record_modality_coverage_batches (
 transaction_id xid8 NOT NULL,
 changes jsonb NOT NULL
) WITH (
 vacuum_truncate = false,
 autovacuum_vacuum_threshold = 20,
 autovacuum_vacuum_scale_factor = 0.02
);
CREATE INDEX record_modality_coverage_batches_by_transaction
 ON record_modality_coverage_batches (transaction_id);
