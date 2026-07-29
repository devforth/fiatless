BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- No sweep relation is touched here, so this rollback takes no LOCK TABLE at
-- all and cannot enter the ordering that deadlocks a live queue writer (see
-- internal/schemaupgrade/rollback_lock_order_test.go). Keep it that way: if a
-- future revision of this migration ever reaches a sweep execution table, it
-- must lock public.evm_sweep_sessions first.

-- Revoke before dropping the guard, never after: between the two statements the
-- console must not hold INSERT with the namespace check already gone.
REVOKE INSERT ON TABLE public.audit_events FROM fiatless_admin;

DROP TRIGGER IF EXISTS audit_events_console_namespace ON public.audit_events;
DROP FUNCTION IF EXISTS public.enforce_console_audit_namespace();

-- A faithful inverse, not a repair. Rolling back returns the console to the
-- state 107 exists to fix: its mutations succeed and record nobody. Rows
-- already written stay — audit_events is append-only and this migration does
-- not get to erase evidence.

COMMIT;
