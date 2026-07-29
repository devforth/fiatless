BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- No sweep relation is touched here, so this rollback takes no LOCK TABLE at
-- all and cannot enter the ordering that deadlocks a live queue writer (see
-- internal/schemaupgrade/rollback_lock_order_test.go). Keep it that way: if a
-- future revision of this migration ever reaches a sweep execution table, it
-- must lock public.evm_sweep_sessions first.

DROP INDEX IF EXISTS public.idx_deposit_wallets_history_enrollment;

ALTER TABLE public.deposit_wallets
    DROP CONSTRAINT IF EXISTS ck_deposit_wallets_history_enrollment_error,
    DROP CONSTRAINT IF EXISTS ck_deposit_wallets_history_enrollment_attempts;

-- A faithful inverse, not a repair. Rolling back returns enrollment to the
-- state 111 exists to fix, and drops the record of which wallets could not be
-- enrolled. A wallet already moved to history_sync_status='failed' stays there
-- and remains resumable; that column predates this migration.
ALTER TABLE public.deposit_wallets
    DROP COLUMN IF EXISTS history_enrollment_error_at,
    DROP COLUMN IF EXISTS history_enrollment_error,
    DROP COLUMN IF EXISTS history_enrollment_attempts;

COMMIT;
