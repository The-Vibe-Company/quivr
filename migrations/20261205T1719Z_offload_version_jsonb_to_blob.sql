-- Legacy binaries continue to use the inline columns during the expansion.
-- Include both references in any future canonical Blob collection. Foreign
-- keys into existing relations require a separate contract migration.
ALTER TABLE record_versions
 ADD COLUMN extensions_blob_id text,
 ADD COLUMN provenance_blob_id text;

-- Keep the Part lookup key and byte ranges. Vacuum after replacements and
-- analyze after inserts without waiting for a large fraction of the table.
ALTER TABLE version_parts SET (
 autovacuum_vacuum_threshold = 500,
 autovacuum_vacuum_scale_factor = 0.005,
 autovacuum_analyze_threshold = 500,
 autovacuum_analyze_scale_factor = 0.01
);

CREATE TABLE version_metadata_compaction (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 enabled boolean NOT NULL DEFAULT false,
 organization text NOT NULL DEFAULT '',
 version_id text NOT NULL DEFAULT ''
);
