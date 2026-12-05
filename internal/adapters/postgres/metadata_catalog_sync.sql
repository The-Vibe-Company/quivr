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

-- Publishers pin live dictionary rows with KEY SHARE before writing postings.
-- A pruner can take UPDATE only if those pins are absent. The existence
-- check after taking the lock must see every committed posting for the value.
CREATE OR REPLACE FUNCTION projection_metadata_compact_prune(
    sid integer, fields integer[], vals integer[], enqueue boolean
) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    locked_fields integer[];
    locked_vals integer[];
BEGIN
    IF current_setting('transaction_isolation') IN ('read committed','read uncommitted') THEN
        SELECT array_agg(d.field_id ORDER BY d.field_id,d.val_id),
               array_agg(d.val_id ORDER BY d.field_id,d.val_id)
        INTO locked_fields,locked_vals
        FROM (
            SELECT d.field_id,d.val_id FROM facet_values d
            JOIN (SELECT DISTINCT field_id,val_id FROM unnest(fields,vals) AS k(field_id,val_id)) k
                USING (field_id,val_id)
            WHERE d.scope_id=sid
              AND (NOT enqueue OR NOT EXISTS (SELECT FROM facet_postings p
                     WHERE (p.scope_id,p.field_id,p.val_id)=(sid,d.field_id,d.val_id)))
            ORDER BY d.field_id,d.val_id FOR UPDATE OF d SKIP LOCKED
        ) d;

        IF NOT enqueue THEN
            -- Check postings again after consuming visible receipts. A
            -- concurrent remover can append a new receipt without waiting.
            DELETE FROM facet_value_prunes q USING unnest(fields,vals) AS k(field_id,val_id)
            WHERE (q.scope_id,q.field_id,q.val_id)=(sid,k.field_id,k.val_id)
              AND (EXISTS (SELECT FROM unnest(locked_fields,locked_vals) AS l(field_id,val_id)
                           WHERE (l.field_id,l.val_id)=(k.field_id,k.val_id))
                   OR NOT EXISTS (SELECT FROM facet_values d
                                  WHERE (d.scope_id,d.field_id,d.val_id)=(sid,k.field_id,k.val_id)));
        END IF;

        DELETE FROM facet_values d USING unnest(locked_fields,locked_vals) AS k(field_id,val_id)
        WHERE (d.scope_id,d.field_id,d.val_id)=(sid,k.field_id,k.val_id)
          AND NOT EXISTS (SELECT FROM facet_postings p
                          WHERE (p.scope_id,p.field_id,p.val_id)=(sid,k.field_id,k.val_id));
    END IF;

    IF enqueue THEN
        INSERT INTO facet_value_prunes (scope_id,field_id,val_id)
        SELECT sid,k.field_id,k.val_id FROM unnest(fields,vals) AS k(field_id,val_id)
        WHERE EXISTS (SELECT FROM facet_values d WHERE (d.scope_id,d.field_id,d.val_id)=(sid,k.field_id,k.val_id))
          AND NOT EXISTS (SELECT FROM unnest(locked_fields,locked_vals) AS l(field_id,val_id)
                          WHERE (l.field_id,l.val_id)=(k.field_id,k.val_id))
        ORDER BY k.field_id,k.val_id;
    END IF;
END $$;

CREATE OR REPLACE FUNCTION projection_metadata_compact_sync() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    batch record;
    sid integer;
    unavailable boolean;
    closed boolean;
    removed_fields integer[];
    removed_values integer[];
    members jsonb;
    complete boolean;
BEGIN
    -- The global cutoff can neither miss an in-flight legacy writer nor
    -- invert the writers' lock order. Scope retirement uses the next lock.
    SELECT retired INTO STRICT closed FROM facet_legacy_retirement FOR SHARE;
    IF TG_OP = 'DELETE' THEN
        FOR batch IN
            SELECT DISTINCT s.scope_id,s.organization,s.corpus_id,s.generation_id
            FROM facet_scopes s JOIN facet_versions v USING (scope_id)
            JOIN old_rows o ON (s.organization,s.generation_id,v.version_id)=(o.organization,o.generation_id,o.version_id)
            ORDER BY s.organization,s.corpus_id,s.generation_id
        LOOP
            sid := batch.scope_id;
            PERFORM 1 FROM facet_scopes WHERE scope_id=sid FOR SHARE;
            WITH removed_versions AS (
                DELETE FROM facet_versions v USING old_rows o
                WHERE v.scope_id=sid AND (batch.organization,batch.generation_id,v.version_id)=
                      (o.organization,o.generation_id,o.version_id)
                RETURNING v.version_int
            ), removed_postings AS (
                DELETE FROM facet_postings p USING removed_versions r
                -- Keep scope as a residual fence. A scope_id index qual
                -- can choose the postings primary index and scan the scope.
                WHERE p.version_int=r.version_int AND p.scope_id IS NOT DISTINCT FROM sid
                RETURNING p.field_id,p.val_id
            )
            SELECT array_agg(field_id ORDER BY field_id,val_id),array_agg(val_id ORDER BY field_id,val_id)
            INTO removed_fields,removed_values FROM (SELECT DISTINCT field_id,val_id FROM removed_postings) touched;
            IF removed_fields IS NOT NULL THEN
                PERFORM projection_metadata_compact_prune(sid,removed_fields,removed_values,true);
            END IF;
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
        INSERT INTO facet_scopes (organization,corpus_id,generation_id,legacy_retired)
        SELECT batch.organization,batch.corpus_id,batch.generation_id,closed
        WHERE NOT EXISTS (SELECT FROM facet_scopes WHERE (organization,corpus_id,generation_id)=
                          (batch.organization,batch.corpus_id,batch.generation_id))
        ON CONFLICT (organization,corpus_id,generation_id) DO NOTHING;

        BEGIN
            SELECT scope_id,compact_unavailable INTO STRICT sid,unavailable FROM facet_scopes
            WHERE (organization,corpus_id,generation_id)=(batch.organization,batch.corpus_id,batch.generation_id)
            FOR SHARE;
            IF unavailable THEN CONTINUE; END IF;

            INSERT INTO facet_versions (scope_id,version_id)
            SELECT sid,version_id FROM unnest(batch.versions) AS ids(version_id)
            WHERE NOT EXISTS (SELECT FROM facet_versions v WHERE (v.scope_id,v.version_id)=(sid,ids.version_id))
            ON CONFLICT (scope_id,version_id) DO NOTHING;

            IF TG_OP = 'UPDATE' THEN
                WITH removed AS (
                    DELETE FROM facet_postings p USING facet_versions v
                    WHERE v.scope_id=sid AND v.version_id=ANY(batch.versions)
                      AND p.version_int=v.version_int AND p.scope_id IS NOT DISTINCT FROM sid
                    RETURNING p.field_id,p.val_id
                )
                SELECT array_agg(field_id ORDER BY field_id,val_id),array_agg(val_id ORDER BY field_id,val_id)
                INTO removed_fields,removed_values
                FROM (SELECT DISTINCT field_id,val_id FROM removed) touched;
            END IF;

            SELECT jsonb_agg(to_jsonb(m)) INTO members
            FROM (
                SELECT DISTINCT v.version_int,entry.key AS field,member.value
                FROM new_rows n JOIN facet_versions v ON (v.scope_id,v.version_id)=(sid,n.version_id)
                CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(n.data)='object' THEN n.data ELSE '{}'::jsonb END) entry
                CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(entry.value)='array'
                    THEN entry.value ELSE jsonb_build_array(entry.value) END) member
                WHERE n.organization=batch.organization AND n.generation_id=batch.generation_id
                  AND n.version_id=ANY(batch.versions) AND jsonb_typeof(member.value) IN ('string','number','boolean')
            ) m;

            INSERT INTO facet_fields (scope_id,field_id,field)
            SELECT sid,CASE WHEN EXISTS (SELECT FROM facet_fields WHERE (scope_id,field_id)=(sid,2147483647))
                            THEN 2147483648::bigint ELSE nextval('facet_field_ids') END,missing.field
            FROM (
                SELECT DISTINCT m.field FROM jsonb_to_recordset(members) AS m(field text)
                WHERE NOT EXISTS (SELECT FROM facet_fields f WHERE (f.scope_id,f.field)=(sid,m.field))
                ORDER BY m.field
            ) missing ON CONFLICT (scope_id,field) DO NOTHING;

            LOOP
                INSERT INTO facet_values (scope_id,field_id,val_id,value,date_epoch_ms)
                SELECT sid,missing.field_id,nextval('facet_value_ids'),missing.value,
                       CASE WHEN jsonb_typeof(missing.value)='string' THEN projection_metadata_filter_epoch(missing.value #>> '{}') END
                FROM (
                    SELECT DISTINCT f.field_id,m.value FROM jsonb_to_recordset(members) AS m(field text,value jsonb)
                    JOIN facet_fields f ON (f.scope_id,f.field)=(sid,m.field)
                    WHERE NOT EXISTS (SELECT FROM facet_values d WHERE (d.scope_id,d.field_id,d.value)=(sid,f.field_id,m.value))
                    ORDER BY f.field_id,m.value
                ) missing ON CONFLICT (scope_id,field_id,value) DO NOTHING;

                -- A separate statement sees the winning insert after a
                -- conflict. The pin also excludes concurrent reclamation.
                WITH wanted AS MATERIALIZED (
                    SELECT m.version_int,f.field_id,m.value
                    FROM jsonb_to_recordset(members) AS m(version_int bigint,field text,value jsonb)
                    JOIN facet_fields f ON (f.scope_id,f.field)=(sid,m.field)
                ), keys AS MATERIALIZED (
                    SELECT DISTINCT field_id,value FROM wanted
                ), pinned AS MATERIALIZED (
                    SELECT d.field_id,d.val_id,d.value FROM keys k
                    JOIN facet_values d ON (d.scope_id,d.field_id,d.value)=(sid,k.field_id,k.value)
                    ORDER BY d.field_id,d.value FOR KEY SHARE OF d
                ), posted AS (
                    INSERT INTO facet_postings (scope_id,field_id,val_id,version_int)
                    SELECT sid,d.field_id,d.val_id,w.version_int FROM wanted w JOIN pinned d USING (field_id,value)
                    ORDER BY d.field_id,d.val_id,w.version_int
                    ON CONFLICT (scope_id,field_id,val_id,version_int) DO NOTHING
                )
                SELECT (SELECT count(*) FROM pinned)=(SELECT count(*) FROM keys) INTO complete;
                EXIT WHEN complete;
                -- A pruner removed a value before its pin. A fresh
                -- statement can allocate it again at READ COMMITTED.
                IF current_setting('transaction_isolation') IN ('repeatable read','serializable') THEN
                    RAISE EXCEPTION 'facet dictionary changed during publication' USING ERRCODE='40001';
                END IF;
            END LOOP;
            IF TG_OP = 'UPDATE' AND removed_fields IS NOT NULL THEN
                -- Values reposted by this transaction stay live until a
                -- later removal. Keep their shared pins through any INSERT
                -- trigger for the same upsert.
                SELECT array_agg(k.field_id ORDER BY k.field_id,k.val_id),
                       array_agg(k.val_id ORDER BY k.field_id,k.val_id)
                INTO removed_fields,removed_values
                FROM unnest(removed_fields,removed_values) AS k(field_id,val_id)
                WHERE NOT EXISTS (
                    SELECT FROM facet_versions v JOIN facet_postings p
                        ON p.version_int=v.version_int AND p.scope_id IS NOT DISTINCT FROM sid
                    WHERE v.scope_id=sid AND v.version_id=ANY(batch.versions)
                      AND (p.field_id,p.val_id)=(k.field_id,k.val_id)
                );
                PERFORM projection_metadata_compact_prune(sid,removed_fields,removed_values,true);
            END IF;
        EXCEPTION WHEN numeric_value_out_of_range OR sequence_generator_limit_exceeded THEN
            -- Release the subtransaction's pins before marking the scope.
            -- Source metadata and legacy writes can still publish.
            UPDATE facet_scopes SET compact_unavailable=true WHERE scope_id=sid AND NOT compact_unavailable;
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
        -- The cluster-wide facet_value_ids sequence supplies negative IDs to
        -- every scope. A replacement generation cannot reset that sequence.
        -- After a purge, verify the old scope has no sources or derived entries.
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
    -- The checks must see writers that committed while this lock waited.
    IF current_setting('transaction_isolation') IN ('repeatable read','serializable') THEN
        RAISE EXCEPTION 'facet retirement requires a fresh snapshot after acquiring its fence'
            USING ERRCODE='25001';
    END IF;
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
