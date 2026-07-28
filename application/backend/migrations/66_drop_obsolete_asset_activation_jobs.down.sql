BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 66 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- There is no rollback.
--
-- The table this migration drops has no writer, no reader and no runner; the
-- rows it may still hold on an upgraded database describe a machine that was
-- deleted. Recreating an empty copy of it would restore a schema object and none
-- of the state, which is not a rollback — it is a second, quieter way to have
-- the same dead table. Recreating it with its rows is not possible at all: DROP
-- TABLE took them.
--
-- This file is deliberately a no-op so a `migrate down` past 66 still runs.
-- Migration 4's rollback no longer mentions the table either — the same in-place
-- edit removed it from there — so the full tear-down path is unaffected.

COMMIT;
