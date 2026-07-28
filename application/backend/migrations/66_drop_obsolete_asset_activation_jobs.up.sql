BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 66 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 66 — forward-drop the obsolete asset_activation_jobs table.
--
-- # What this is
--
-- Migration 4 originally created asset_activation_jobs, the four-phase
-- boundary/coverage/live-handoff/complete activation machine, and migration 24
-- granted fiatless_runtime SELECT/INSERT/UPDATE/DELETE on it. Both files were
-- later EDITED IN PLACE to remove it, because the machine was deleted: it never
-- had a runner, so an admitted token sat in 'pending' forever (see the note at
-- internal/ops/assets.go:142).
--
-- Versioned `migrate up` never re-runs a recorded version, so a fresh install
-- has no such table and an upgraded database still has it — with a live runtime
-- write grant on a table nothing reads. Deleting the CREATE from migration 4 did
-- not delete the table; only this does.
--
-- # What was checked before dropping
--
--   * Go: the only occurrence of the name in the tree is the explanatory comment
--     at internal/ops/assets.go:142 and a stale "must not exist after rollback"
--     assertion in durable_job_foundation_test.go. Neither reads the table.
--   * SQL: no current migration references it; no view, function or foreign key
--     in the upgraded schema depends on it (pg_constraint.confrelid and pg_proc
--     both come back empty).
--   * AdminForth: no resource is declared over it, which is why migration 24
--     granted it to fiatless_runtime only and never to fiatless_admin.
--
-- Dropping the table takes its indexes, constraints, trigger and ACL with it;
-- the trigger's function is not owned by the table and is dropped explicitly.
-- IF EXISTS on both, because a fresh install never had either.

DROP TABLE IF EXISTS public.asset_activation_jobs;
DROP FUNCTION IF EXISTS public.protect_asset_activation_job_identity();

COMMIT;
