-- Epoch values are materialized at publication, not cast in an index expression.
-- PostgreSQL's negative years count BC from -1; RFC3339 uses astronomical year 0.
CREATE OR REPLACE FUNCTION projection_metadata_filter_epoch(input text) RETURNS bigint
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
    parts text[];
    year_number integer;
    offset_seconds integer := 0;
    instant timestamp;
BEGIN
    parts := regexp_match(input, '^(-?[0-9]{4,5})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2}(\.[0-9]{1,9})?)(Z|[+-][0-9]{2}:[0-9]{2})$');
    IF parts IS NULL THEN RETURN NULL; END IF;
    year_number := parts[1]::integer;
    IF year_number <= 0 THEN year_number := year_number - 1; END IF;
    instant := make_timestamp(year_number,parts[2]::integer,parts[3]::integer,
                              parts[4]::integer,parts[5]::integer,parts[6]::double precision);
    IF parts[8] <> 'Z' THEN
        offset_seconds := (substring(parts[8],2,2)::integer*60 + substring(parts[8],5,2)::integer)*60;
        IF left(parts[8],1) = '-' THEN offset_seconds := -offset_seconds; END IF;
    END IF;
    RETURN floor(extract(epoch FROM instant)*1000)::bigint - offset_seconds::bigint*1000;
EXCEPTION WHEN datetime_field_overflow OR invalid_datetime_format OR numeric_value_out_of_range THEN
    RETURN NULL;
END $$;

-- Synchronization is set-based: one statement trigger per event reads that
-- statement's transition table, so a bulk upsert or rebuild pays one corpus
-- resolution, one delete and one insert per statement instead of per row.
-- The marker is decided before the row is stored, so no second tuple is written.
--
-- Readiness (all three lookup indexes valid) is probed once per transaction.
-- While an index build is pending, sources stay on the durable pending marker
-- and no derived entries are written; old binaries rely on the same marker.
CREATE OR REPLACE FUNCTION projection_metadata_filter_mark() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    ready text := current_setting('quivr.projection_metadata_filter_ready', true);
BEGIN
    IF ready IS NULL OR ready NOT IN ('t','f') THEN
        SELECT CASE WHEN count(*)=3 THEN 't' ELSE 'f' END INTO ready FROM pg_index
        WHERE indexrelid IN (to_regclass('projection_metadata_filter_source'),
                            to_regclass('projection_metadata_filter_values_lookup'),
                            to_regclass('projection_metadata_filter_dates_lookup')) AND indisvalid;
        PERFORM set_config('quivr.projection_metadata_filter_ready', ready, true);
    END IF;
    NEW.filter_indexed := ready = 't';
    RETURN NEW;
END $$;

-- The INSERT and UPDATE triggers expose the stored rows as new_rows; DELETE
-- exposes old_rows. Rows left pending by the marker are skipped. Source-row
-- locking serializes repeated publication, bootstrap, replacement and
-- deletion with their derived entries, because this runs after the statement
-- has locked and written every source row.
-- Resolve publications made before materialization as well as backfills of
-- already materialized Versions.
CREATE OR REPLACE FUNCTION projection_metadata_corpus(org text, vid text) RETURNS text
LANGUAGE sql STABLE AS $$
    SELECT r.corpus_id FROM accepted_revisions a JOIN records r
        ON (r.organization,r.id)=(a.organization,a.record_id)
        WHERE a.organization=org AND a.version_id=vid
    UNION ALL
    SELECT r.corpus_id FROM record_versions v JOIN records r
        ON (r.organization,r.id)=(v.organization,v.record_id)
        WHERE v.organization=org AND v.id=vid
    LIMIT 1
$$;

CREATE OR REPLACE FUNCTION projection_metadata_compact_mark() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.compact_indexed := true;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION projection_metadata_compact_sync() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    batch record;
    sid integer;
    unavailable boolean;
    removed_fields smallint[];
    removed_values integer[];
BEGIN
    -- Take the global fence before any scope locks. A concurrent cutoff
    -- can neither miss a legacy writer nor invert the writers' lock order.
    PERFORM 1 FROM facet_legacy_retirement FOR SHARE;
    IF TG_OP = 'DELETE' THEN
        FOR batch IN
            SELECT DISTINCT s.scope_id,s.organization,s.corpus_id,s.generation_id
            FROM facet_scopes s JOIN facet_versions v USING (scope_id)
            JOIN old_rows o ON (s.organization,s.generation_id,v.version_id)=(o.organization,o.generation_id,o.version_id)
            ORDER BY s.organization,s.corpus_id,s.generation_id
        LOOP
            sid := batch.scope_id;
            UPDATE facet_scopes SET legacy_retired=legacy_retired WHERE scope_id=sid;
            WITH removed_versions AS (
                DELETE FROM facet_versions v USING facet_scopes s, old_rows o
                WHERE s.scope_id=sid AND v.scope_id=sid AND (s.organization,s.generation_id,v.version_id)=
                      (o.organization,o.generation_id,o.version_id)
                RETURNING v.version_int
            ), removed_postings AS (
                DELETE FROM facet_postings p USING removed_versions r
                WHERE (p.scope_id,p.version_int)=(sid,r.version_int)
                RETURNING p.field_id,p.val_id
            ), touched AS (
                SELECT DISTINCT field_id,val_id FROM removed_postings
            )
            DELETE FROM facet_values d USING touched t
            WHERE (d.scope_id,d.field_id,d.val_id)=(sid,t.field_id,t.val_id)
              -- The CTEs share a snapshot, so explicitly subtract the
              -- Versions deleted by this statement from the remaining uses.
              AND NOT EXISTS (
                SELECT FROM facet_postings p WHERE (p.scope_id,p.field_id,p.val_id)=(sid,t.field_id,t.val_id)
                  AND NOT EXISTS (SELECT FROM removed_versions r WHERE r.version_int=p.version_int)
              );
        END LOOP;
        RETURN NULL;
    END IF;

    FOR batch IN
        SELECT organization,corpus_id,generation_id,array_agg(version_id ORDER BY version_id) AS versions
        FROM (
            SELECT n.organization,projection_metadata_corpus(n.organization,n.version_id) AS corpus_id,
                   n.generation_id,n.version_id
            FROM new_rows n WHERE n.compact_indexed
        ) resolved WHERE corpus_id IS NOT NULL
        GROUP BY organization,corpus_id,generation_id ORDER BY organization,corpus_id,generation_id
    LOOP
        INSERT INTO facet_scopes (organization,corpus_id,generation_id)
        SELECT batch.organization,batch.corpus_id,batch.generation_id
        WHERE NOT EXISTS (SELECT FROM facet_scopes WHERE (organization,corpus_id,generation_id)=
                          (batch.organization,batch.corpus_id,batch.generation_id))
        ON CONFLICT (organization,corpus_id,generation_id) DO NOTHING;

        -- Write the scope fence even when the flag is unchanged. A writer
        -- with an older repeatable-read snapshot must retry before allocating
        -- dictionary IDs or removing values referenced by a newer writer.
        UPDATE facet_scopes SET legacy_retired=legacy_retired
        WHERE (organization,corpus_id,generation_id)=(batch.organization,batch.corpus_id,batch.generation_id)
        RETURNING scope_id,compact_unavailable INTO STRICT sid,unavailable;
        IF unavailable THEN CONTINUE; END IF;

        BEGIN
            INSERT INTO facet_versions (scope_id,version_id)
            SELECT sid,version_id FROM unnest(batch.versions) AS ids(version_id)
            WHERE NOT EXISTS (SELECT FROM facet_versions v WHERE (v.scope_id,v.version_id)=(sid,ids.version_id));

            IF TG_OP = 'UPDATE' THEN
                WITH removed AS (
                    DELETE FROM facet_postings p USING facet_versions v
                    WHERE v.scope_id=sid AND v.version_id=ANY(batch.versions)
                      AND (p.scope_id,p.version_int)=(v.scope_id,v.version_int)
                    RETURNING p.field_id,p.val_id
                )
                SELECT array_agg(field_id ORDER BY field_id,val_id),array_agg(val_id ORDER BY field_id,val_id)
                INTO removed_fields,removed_values
                FROM (SELECT DISTINCT field_id,val_id FROM removed) touched;
            END IF;

            WITH members AS MATERIALIZED (
                SELECT DISTINCT v.version_int,entry.key AS field,member.value
                FROM new_rows n JOIN facet_versions v ON (v.scope_id,v.version_id)=(sid,n.version_id)
                CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(n.data)='object' THEN n.data ELSE '{}'::jsonb END) entry
                CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(entry.value)='array'
                    THEN entry.value ELSE jsonb_build_array(entry.value) END) member
                WHERE n.organization=batch.organization AND n.generation_id=batch.generation_id
                  AND n.version_id=ANY(batch.versions) AND jsonb_typeof(member.value) IN ('string','number','boolean')
            ), missing_fields AS (
                SELECT DISTINCT m.field FROM members m
                WHERE NOT EXISTS (SELECT FROM facet_fields f WHERE (f.scope_id,f.field)=(sid,m.field))
            ), numbered_fields AS MATERIALIZED (
                SELECT COALESCE((SELECT max(field_id)::integer FROM facet_fields WHERE scope_id=sid),-32769)
                        +row_number() OVER (ORDER BY field) AS field_id,field
                FROM missing_fields
            ), capacity AS (
                SELECT COALESCE(max(field_id)<=32767,true) AS fits FROM numbered_fields
            ), unavailable_scope AS (
                -- Enforce the dictionary's capacity before casting IDs.
                -- The source projection and its legacy writes can continue.
                UPDATE facet_scopes SET compact_unavailable=true
                WHERE scope_id=sid AND NOT (SELECT fits FROM capacity)
            ), inserted_fields AS (
                INSERT INTO facet_fields (scope_id,field_id,field)
                SELECT sid,field_id,field FROM numbered_fields WHERE (SELECT fits FROM capacity)
                RETURNING field_id,field
            ), fields AS MATERIALIZED (
                SELECT field_id,field FROM facet_fields WHERE scope_id=sid
                UNION ALL SELECT field_id,field FROM inserted_fields
            ), missing_values AS (
                SELECT DISTINCT f.field_id,m.value FROM members m JOIN fields f USING (field)
                WHERE (SELECT fits FROM capacity)
                  AND NOT EXISTS (SELECT FROM facet_values d WHERE (d.scope_id,d.field_id,d.value)=(sid,f.field_id,m.value))
            ), inserted_values AS (
                INSERT INTO facet_values (scope_id,field_id,val_id,value,date_epoch_ms)
                SELECT sid,field_id,
                    COALESCE((SELECT max(val_id) FROM facet_values d WHERE (d.scope_id,d.field_id)=(sid,m.field_id)),0)
                    +row_number() OVER (PARTITION BY field_id ORDER BY value),value,
                    CASE WHEN jsonb_typeof(value)='string' THEN projection_metadata_filter_epoch(value #>> '{}') END
                FROM missing_values m RETURNING field_id,val_id,value
            ), dictionary AS (
                SELECT field_id,val_id,value FROM facet_values WHERE scope_id=sid
                UNION ALL SELECT field_id,val_id,value FROM inserted_values
            )
            INSERT INTO facet_postings (scope_id,field_id,val_id,version_int)
            SELECT sid,d.field_id,d.val_id,m.version_int
            FROM members m JOIN fields f USING (field)
            JOIN dictionary d ON (d.field_id,d.value)=(f.field_id,m.value)
            WHERE (SELECT fits FROM capacity)
            ORDER BY d.field_id,d.val_id,m.version_int
            ON CONFLICT (scope_id,field_id,val_id,version_int) DO NOTHING;
            IF TG_OP = 'UPDATE' THEN
                DELETE FROM facet_values d USING unnest(removed_fields,removed_values) AS touched(field_id,val_id)
                WHERE (d.scope_id,d.field_id,d.val_id)=(sid,touched.field_id,touched.val_id)
                  AND NOT EXISTS (SELECT FROM facet_postings p
                                  WHERE (p.scope_id,p.field_id,p.val_id)=(sid,d.field_id,d.val_id));
            END IF;
        EXCEPTION WHEN numeric_value_out_of_range THEN
            -- Value IDs also have a fixed width. Roll back this batch of
            -- compact writes and keep publishing through the fallback path.
            UPDATE facet_scopes SET compact_unavailable=true WHERE scope_id=sid;
        END;
    END LOOP;
    RETURN NULL;
END $$;

INSERT INTO facet_legacy_retirement DEFAULT VALUES ON CONFLICT DO NOTHING;

CREATE OR REPLACE FUNCTION projection_metadata_filter_sync() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    closed boolean;
BEGIN
    -- The global cutoff takes this lock exclusively. Retirement is an
    -- explicit post-rollout operation and writers already on this version
    -- may continue publishing throughout the batched prune.
    SELECT retired INTO STRICT closed FROM facet_legacy_retirement FOR SHARE;
    IF closed THEN RETURN NULL; END IF;
    IF TG_OP = 'DELETE' THEN
        DELETE FROM projection_metadata_filter_values v USING old_rows o
        WHERE (v.organization,v.version_id,v.generation_id)=(o.organization,o.version_id,o.generation_id)
          AND NOT EXISTS (SELECT FROM facet_scopes s WHERE s.legacy_retired
                          AND (s.organization,s.corpus_id,s.generation_id)=(v.organization,v.corpus_id,v.generation_id));
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        -- A compact-only bootstrap leaves existing legacy rows untouched.
        IF NOT EXISTS (
            SELECT FROM new_rows n LEFT JOIN old_rows o USING (organization,version_id,generation_id)
            WHERE n.filter_indexed AND NOT COALESCE(
                o.filter_indexed AND NOT o.compact_indexed AND n.compact_indexed AND o.data=n.data,false)
        ) THEN RETURN NULL; END IF;
    END IF;
    DELETE FROM projection_metadata_filter_values v USING new_rows n
    WHERE n.filter_indexed AND (v.organization,v.version_id,v.generation_id)=(n.organization,n.version_id,n.generation_id)
      AND NOT EXISTS (SELECT FROM facet_scopes s WHERE s.legacy_retired
                      AND (s.organization,s.corpus_id,s.generation_id)=(v.organization,v.corpus_id,v.generation_id));
    INSERT INTO projection_metadata_filter_values
        (organization,corpus_id,generation_id,version_id,field,value,date_epoch_ms)
    SELECT DISTINCT n.organization,s.corpus_id,n.generation_id,n.version_id,
        entry.key,member.value,
        CASE WHEN jsonb_typeof(member.value)='string'
            THEN projection_metadata_filter_epoch(member.value #>> '{}') END
    FROM new_rows n
    JOIN facet_scopes s ON (s.organization,s.corpus_id,s.generation_id)=
        (n.organization,projection_metadata_corpus(n.organization,n.version_id),n.generation_id)
    CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(n.data)='object' THEN n.data ELSE '{}'::jsonb END) entry
    CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(entry.value)='array'
        THEN entry.value ELSE jsonb_build_array(entry.value) END) member
    WHERE n.filter_indexed AND NOT s.legacy_retired AND jsonb_typeof(member.value) IN ('string','number','boolean');
    RETURN NULL;
END $$;

-- Call only after draining every binary that requires the legacy projection.
-- Parity is checked in a single MVCC snapshot. A writer racing the check
-- updates both representations and takes the same scope lock before committing.
CREATE OR REPLACE FUNCTION retire_legacy_facet_scope(org text, corpus text, generation text) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    sid integer;
    retired boolean;
    unavailable boolean;
BEGIN
    SELECT scope_id,legacy_retired,compact_unavailable INTO STRICT sid,retired,unavailable FROM facet_scopes
    WHERE (organization,corpus_id,generation_id)=(org,corpus,generation);
    IF retired THEN RETURN; END IF;
    IF unavailable THEN
        -- A replacement Generation can use a fresh dictionary. After a
        -- purge, verify the old scope has no sources or derived entries.
        -- Serialize this check with any publication to the scope.
        PERFORM 1 FROM facet_scopes WHERE scope_id=sid FOR NO KEY UPDATE;
        IF EXISTS (SELECT FROM projection_metadata pm WHERE pm.organization=org AND pm.generation_id=generation
                   AND projection_metadata_corpus(pm.organization,pm.version_id)=corpus)
            OR EXISTS (SELECT FROM facet_postings WHERE scope_id=sid)
            OR EXISTS (SELECT FROM projection_metadata_filter_values
                       WHERE (organization,corpus_id,generation_id)=(org,corpus,generation)) THEN
            RAISE EXCEPTION 'compact facet IDs are exhausted; rebuild and purge this generation before retirement';
        END IF;
        UPDATE facet_scopes SET legacy_retired=true,compact_unavailable=false WHERE scope_id=sid;
        RETURN;
    END IF;
    IF EXISTS (SELECT FROM projection_metadata WHERE organization=org AND generation_id=generation
               AND (NOT compact_indexed OR NOT filter_indexed)) THEN
        RAISE EXCEPTION 'facet backfill is incomplete';
    END IF;
    IF EXISTS (
        WITH legacy AS MATERIALIZED (
            SELECT version_id,field,value,date_epoch_ms FROM projection_metadata_filter_values
            WHERE (organization,corpus_id,generation_id)=(org,corpus,generation)
        ), compact AS MATERIALIZED (
            SELECT v.version_id,f.field,d.value,d.date_epoch_ms FROM facet_postings p
            JOIN facet_versions v USING (scope_id,version_int)
            JOIN facet_fields f USING (scope_id,field_id)
            JOIN facet_values d USING (scope_id,field_id,val_id)
            WHERE p.scope_id=sid
        )
        (TABLE legacy EXCEPT ALL TABLE compact) UNION ALL (TABLE compact EXCEPT ALL TABLE legacy)
    ) THEN
        RAISE EXCEPTION 'legacy and compact facets differ';
    END IF;
    UPDATE facet_scopes SET legacy_retired=true WHERE scope_id=sid AND NOT compact_unavailable;
    IF NOT FOUND THEN RAISE EXCEPTION 'compact facet IDs are exhausted for this scope'; END IF;
END $$;

-- After all scopes are retired and pruned, permanently stop legacy writes
-- even for new generations. Index maintenance can then drop the old indexes.
CREATE OR REPLACE FUNCTION finish_legacy_facet_retirement() RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    closed boolean;
BEGIN
    SELECT retired INTO STRICT closed FROM facet_legacy_retirement FOR UPDATE;
    IF closed THEN RETURN; END IF;
    IF EXISTS (SELECT FROM facet_scopes WHERE NOT legacy_retired)
        OR EXISTS (SELECT FROM projection_metadata WHERE NOT compact_indexed OR NOT filter_indexed)
        OR EXISTS (SELECT FROM projection_metadata_filter_values) THEN
        RAISE EXCEPTION 'retire and prune all legacy facet scopes first';
    END IF;
    UPDATE facet_legacy_retirement SET retired=true;
END $$;

-- Keep the legacy trigger identities so the previous binary can continue
-- maintaining its own indexes and writing to the expanded schema.
DROP TRIGGER IF EXISTS projection_metadata_filter_mark ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync_update ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_filter_sync_delete ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_compact_mark ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_compact_sync ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_compact_sync_update ON projection_metadata;
DROP TRIGGER IF EXISTS projection_metadata_compact_sync_delete ON projection_metadata;
CREATE TRIGGER projection_metadata_compact_mark BEFORE INSERT OR UPDATE OF data
ON projection_metadata FOR EACH ROW EXECUTE FUNCTION projection_metadata_compact_mark();
CREATE TRIGGER projection_metadata_compact_sync AFTER INSERT
ON projection_metadata REFERENCING NEW TABLE AS new_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_compact_sync();
CREATE TRIGGER projection_metadata_compact_sync_update AFTER UPDATE
ON projection_metadata REFERENCING NEW TABLE AS new_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_compact_sync();
CREATE TRIGGER projection_metadata_compact_sync_delete AFTER DELETE
ON projection_metadata REFERENCING OLD TABLE AS old_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_compact_sync();
CREATE TRIGGER projection_metadata_filter_mark BEFORE INSERT OR UPDATE OF data
ON projection_metadata FOR EACH ROW EXECUTE FUNCTION projection_metadata_filter_mark();
CREATE TRIGGER projection_metadata_filter_sync AFTER INSERT
ON projection_metadata REFERENCING NEW TABLE AS new_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_filter_sync();
CREATE TRIGGER projection_metadata_filter_sync_update AFTER UPDATE
ON projection_metadata REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_filter_sync();
CREATE TRIGGER projection_metadata_filter_sync_delete AFTER DELETE
ON projection_metadata REFERENCING OLD TABLE AS old_rows
FOR EACH STATEMENT EXECUTE FUNCTION projection_metadata_filter_sync();
