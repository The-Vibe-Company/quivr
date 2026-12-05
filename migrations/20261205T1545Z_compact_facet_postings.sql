-- compact_facet_postings
-- Expand only: keep the previous binary compatible. See docs/agents/migrations.md.
ALTER TABLE projection_metadata ADD COLUMN compact_indexed boolean NOT NULL DEFAULT false;

CREATE TABLE facet_scopes (
    scope_id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    organization text NOT NULL,
    corpus_id text NOT NULL,
    generation_id text NOT NULL,
    legacy_retired boolean NOT NULL DEFAULT false,
    compact_unavailable boolean NOT NULL DEFAULT false,
    UNIQUE (organization, corpus_id, generation_id)
);

CREATE TABLE facet_fields (
    scope_id integer NOT NULL,
    -- Synchronization checks the signed capacity before allocating a batch
    -- of field IDs. Exhausted scopes keep publishing and use fallback reads.
    field_id smallint NOT NULL,
    field text NOT NULL,
    PRIMARY KEY (scope_id, field_id),
    UNIQUE (scope_id, field)
);

CREATE TABLE facet_values (
    scope_id integer NOT NULL,
    field_id smallint NOT NULL,
    val_id integer NOT NULL,
    value jsonb NOT NULL,
    date_epoch_ms bigint,
    PRIMARY KEY (scope_id, field_id, val_id),
    UNIQUE (scope_id, field_id, value)
);
CREATE INDEX facet_values_dates ON facet_values (scope_id, field_id, date_epoch_ms, val_id)
    WHERE date_epoch_ms IS NOT NULL;

CREATE TABLE facet_versions (
    scope_id integer NOT NULL,
    version_id text NOT NULL,
    version_int bigint GENERATED ALWAYS AS IDENTITY,
    PRIMARY KEY (scope_id, version_id),
    UNIQUE (scope_id, version_int)
);

CREATE TABLE facet_postings (
    scope_id integer NOT NULL,
    field_id smallint NOT NULL,
    val_id integer NOT NULL,
    version_int bigint NOT NULL,
    PRIMARY KEY (scope_id, field_id, val_id, version_int)
);
CREATE INDEX facet_postings_by_version ON facet_postings (version_int);

-- Maintenance installs a singleton whose row lock fences the global cutover.
CREATE TABLE facet_legacy_retirement (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    retired boolean NOT NULL DEFAULT false
);
