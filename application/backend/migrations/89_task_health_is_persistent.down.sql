BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- No sweep relation is touched here, so this rollback takes no LOCK TABLE at
-- all and cannot enter the ordering that deadlocks a live queue writer (see
-- internal/schemaupgrade/rollback_lock_order_test.go). Keep it that way: if a
-- future revision of this migration ever reaches a sweep execution table, it
-- must lock public.evm_sweep_sessions first.
DROP TABLE IF EXISTS public.task_health;

-- Returns the scrape to what it could read before this migration. It is a
-- faithful inverse, not a repair: rolling back re-breaks /api/v1/metrics for
-- the runtime role, which is the state 89 exists to fix.
REVOKE SELECT ON public.evm_sweep_reconciliation_cases FROM fiatless_runtime;

COMMIT;
