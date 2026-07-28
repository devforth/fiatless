-- Migration 95 down — drop Solana's signed consolidation evidence.
--
-- It REFUSES rather than discards. A row here is immutable evidence that two
-- keys signed a transaction that may have reached the cluster, and dropping the
-- table would delete the only record of the blockhash horizon that could ever
-- prove the transaction did not land.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 95 down must run as fiatless_schema_owner, got %', current_user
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
LOCK TABLE public.evm_sweep_signed_transaction_intents IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.solana_sweep_transaction_intents IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.solana_sweep_transaction_intents) THEN
        RAISE EXCEPTION 'refusing to downgrade: Solana sweep signing evidence exists'
            USING ERRCODE = '55000';
    END IF;
    -- And no intent may claim this protocol without its sidecar. Reaching here
    -- means a Solana intent exists whose typed record was already removed, which
    -- is a state no writer produces — refusing names it instead of leaving a
    -- signed intent with no provable horizon.
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents
         WHERE protocol = 'solana'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: signed Solana sweep intents exist'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS solana_sweep_transaction_intents_immutable
    ON public.solana_sweep_transaction_intents;
DROP TRIGGER IF EXISTS solana_sweep_transaction_intents_validate
    ON public.solana_sweep_transaction_intents;
DROP FUNCTION IF EXISTS public.reject_solana_sweep_transaction_intent_mutation();
DROP FUNCTION IF EXISTS public.validate_new_solana_sweep_transaction_intent();
DROP TABLE IF EXISTS public.solana_sweep_transaction_intents;

COMMIT;
