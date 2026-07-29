BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- No sweep relation is touched here, so this rollback takes no LOCK TABLE at
-- all and cannot enter the ordering that deadlocks a live queue writer (see
-- internal/schemaupgrade/rollback_lock_order_test.go). Keep it that way: if a
-- future revision of this migration ever reaches a sweep execution table, it
-- must lock public.evm_sweep_sessions first.

ALTER TABLE public.admin_users
    DROP CONSTRAINT IF EXISTS ck_admin_users_role;

COMMENT ON COLUMN public.admin_users.role IS NULL;

-- The role VALUES are not mapped back. `superadmin` no longer means anything to
-- the console — nothing reads it — so restoring the string would recreate an
-- account that looks privileged and is not, which is the exact confusion this
-- migration removed. Dropping the constraint is the faithful inverse of what
-- 108 added; the rows stay as the three roles the application understands.

COMMIT;
