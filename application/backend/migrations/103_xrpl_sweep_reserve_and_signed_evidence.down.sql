-- Migration 103 down — drop XRPL's reserve evidence and signed consolidation
-- evidence.
--
-- It REFUSES rather than discards. A reserve row is the only record of what an
-- immutable plan was allowed to keep, and an intent row is the only record of
-- the ledger window that could ever prove a signed consolidation did not land.
-- Dropping either leaves a plan or a signature nothing can be reasoned about.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 103 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- evm_sweep_sessions FIRST, before any other sweep relation.
--
-- This is the lock ORDER every sweep migration takes, up and down alike, and it
-- is not a formality: a live queue writer holds chain policy in RowShare and
-- reaches the execution tables through its insert trigger, so a downgrade that
-- grabbed a sweep relation before the sessions table would close that cycle and
-- be killed as a deadlock rather than waiting cleanly.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_balance_observations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_native_plans IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_signed_transaction_intents IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.xrpl_sweep_account_reserves IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.xrpl_sweep_transaction_intents IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.xrpl_sweep_transaction_intents) THEN
        RAISE EXCEPTION 'refusing to downgrade: XRPL sweep signing evidence exists'
            USING ERRCODE = '55000';
    END IF;
    -- And no intent may claim this protocol without its sidecar. Reaching here
    -- means an XRPL intent exists whose typed record was already removed, which
    -- is a state no writer produces -- refusing names it instead of leaving a
    -- signed intent with no provable window.
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents
         WHERE protocol = 'xrpl'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: signed XRPL sweep intents exist'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM public.xrpl_sweep_account_reserves) THEN
        RAISE EXCEPTION 'refusing to downgrade: XRPL sweep reserve evidence exists'
            USING ERRCODE = '55000';
    END IF;
    -- A plan priced in drops with its reserve evidence gone would be a
    -- consolidation nobody can prove stayed above the reserve.
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_native_plans WHERE fee_mode = 'xrpl_drops'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: XRPL sweep plans exist'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS evm_sweep_native_plans_xrpl_reserve
    ON public.evm_sweep_native_plans;
DROP FUNCTION IF EXISTS public.enforce_xrpl_sweep_native_plan_reserve();

DROP TRIGGER IF EXISTS xrpl_sweep_transaction_intents_immutable
    ON public.xrpl_sweep_transaction_intents;
DROP TRIGGER IF EXISTS xrpl_sweep_transaction_intents_validate
    ON public.xrpl_sweep_transaction_intents;
DROP FUNCTION IF EXISTS public.reject_xrpl_sweep_transaction_intent_mutation();
DROP FUNCTION IF EXISTS public.validate_new_xrpl_sweep_transaction_intent();
DROP TABLE IF EXISTS public.xrpl_sweep_transaction_intents;

DROP TRIGGER IF EXISTS xrpl_sweep_account_reserves_immutable
    ON public.xrpl_sweep_account_reserves;
DROP TRIGGER IF EXISTS xrpl_sweep_account_reserves_validate
    ON public.xrpl_sweep_account_reserves;
DROP FUNCTION IF EXISTS public.reject_xrpl_sweep_account_reserve_mutation();
DROP FUNCTION IF EXISTS public.validate_new_xrpl_sweep_account_reserve();
DROP TABLE IF EXISTS public.xrpl_sweep_account_reserves;

COMMIT;
