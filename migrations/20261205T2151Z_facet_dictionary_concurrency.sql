-- Negative IDs reserve a disjoint range from every previously allocated ID.
CREATE SEQUENCE facet_field_ids AS integer INCREMENT BY -1 MAXVALUE -1 CACHE 32;
CREATE SEQUENCE facet_value_ids AS integer INCREMENT BY -1 MAXVALUE -1 CACHE 32;

-- A writer that cannot safely reclaim a value leaves a durable retry.
CREATE TABLE facet_value_prunes (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 scope_id integer NOT NULL,
 field_id integer NOT NULL,
 val_id integer NOT NULL
);
CREATE INDEX facet_value_prunes_by_value ON facet_value_prunes (scope_id,field_id,val_id);
