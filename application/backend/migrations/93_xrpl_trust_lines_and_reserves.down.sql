-- Migration 93 rollback — the observed trust lines and reserves are forgotten.
--
-- Safe to run unconditionally: both tables hold OBSERVATIONS of chain state, not
-- evidence of anything this deployment did. Re-running the observer rebuilds
-- them from the node. What is NOT safe is rolling this back while migration 94
-- is still applied, because 94's withdrawal guard refuses against these tables
-- and would then refuse against nothing — so 94 must come off first, which is
-- the order `migrate down` uses anyway.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 93 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

DO $migration93_down_guard$
DECLARE
    guard TEXT;
BEGIN
    SELECT p.proname INTO guard
      FROM pg_catalog.pg_proc AS p
      JOIN pg_catalog.pg_namespace AS n ON n.oid = p.pronamespace
     WHERE n.nspname = 'public'
       AND p.proname = 'validate_new_xrpl_transaction_intent'
       AND pg_catalog.pg_get_functiondef(p.oid) LIKE '%xrpl_trust_line_refusal%';
    IF guard IS NOT NULL THEN
        RAISE EXCEPTION
            'cannot roll back migration 93: the XRPL withdrawal guard still refuses against these tables; roll back migration 94 first'
            USING ERRCODE = '55000';
    END IF;
END;
$migration93_down_guard$;

DROP FUNCTION IF EXISTS public.xrpl_trust_line_refusal(UUID, TEXT, UUID, NUMERIC, TEXT);
DROP FUNCTION IF EXISTS public.xrpl_account_can_fund_trust_line(UUID, TEXT);
DROP FUNCTION IF EXISTS public.xrpl_account_spendable_drops(UUID, TEXT);

DROP TRIGGER IF EXISTS xrpl_trust_lines_protected ON public.xrpl_trust_lines;
DROP FUNCTION IF EXISTS public.protect_xrpl_trust_line();
DROP TABLE IF EXISTS public.xrpl_trust_lines;

DROP TRIGGER IF EXISTS xrpl_account_reserves_move_forward ON public.xrpl_account_reserves;
DROP FUNCTION IF EXISTS public.protect_xrpl_account_reserve();
DROP TABLE IF EXISTS public.xrpl_account_reserves;

COMMIT;
