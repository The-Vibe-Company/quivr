import pathlib
import tempfile
import unittest

from trigger_temp_tables import check


class TriggerTempTableTest(unittest.TestCase):
    def test_flags_temp_table_ddl_only_in_trigger_functions(self):
        fixtures = {
            'scripts/staging.sql': r"""
                \set ON_ERROR_STOP on
                SELECT :'setting';
                -- Étape de préparation
                CREATE OR REPLACE FUNCTION public.stage() RETURNS pg_catalog.trigger
                LANGUAGE plpgsql AS $stage$
                BEGIN
                    cReAtE /* staging */ LOCAL TEMPORARY
                        TABLE IF NOT EXISTS scratch (id int);
                    RETURN NEW;
                END
                $stage$;
            """,
            'migrations/001_fixture.sql': """
                -- Vérification du DDL
                CREATE FUNCTION on_ddl() RETURNS event_trigger
                LANGUAGE plpgsql AS 'BEGIN CREATE TEMP TABLE scratch AS SELECT 1; END';

                CREATE FUNCTION safe_stage() RETURNS trigger LANGUAGE plpgsql AS $$
                BEGIN
                    -- CREATE TEMP TABLE scratch (id int);
                    /* CREATE TEMPORARY TABLE scratch (id int); */
                    RAISE NOTICE 'CREATE TEMP TABLE scratch (id int)';
                    RETURN NEW;
                END
                $$;

                CREATE FUNCTION maintenance() RETURNS void LANGUAGE plpgsql AS $$
                BEGIN
                    CREATE TEMP TABLE scratch (id int);
                END
                $$;

                CREATE FUNCTION constant_value() RETURNS integer LANGUAGE sql
                BEGIN ATOMIC SELECT 1; END;
            """,
        }
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            for relative, sql in fixtures.items():
                path = root / relative
                path.parent.mkdir(exist_ok=True)
                path.write_text(sql, encoding='utf-8')
            errors = check(root)

        self.assertEqual(len(errors), 2, errors)
        self.assertIn('migrations/001_fixture.sql: trigger function on_ddl', errors[0])
        self.assertIn('scripts/staging.sql: trigger function public.stage', errors[1])
