BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 44 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Rolling back drops the record of which account sequences have been signed and
-- which ledger windows are still open. While any intent exists that is the only
-- thing standing between one withdrawal and two independently includable
-- transactions, so refuse rather than discard it.
DO $$
DECLARE
    intent_count BIGINT;
BEGIN
    SELECT count(*) INTO intent_count FROM public.xrpl_transaction_intents;
    IF intent_count > 0 THEN
        RAISE EXCEPTION
            'refusing to roll back migration 44: % XRPL transaction intents exist, and dropping them loses the record of which account sequences are still live',
            intent_count
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS xrpl_transaction_intents_validate
    ON public.xrpl_transaction_intents;
DROP FUNCTION IF EXISTS public.validate_new_xrpl_transaction_intent();

-- Restore migration 6's lifecycle guard verbatim: without XRPL's absence proof
-- there is nothing left that could admit a broadcast withdrawal back to the
-- queue, so the arm goes with the function it depends on.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed', 'cancelled')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

DROP FUNCTION IF EXISTS public.xrpl_signed_send_is_provably_absent(UUID, UUID);

DROP TRIGGER IF EXISTS xrpl_transaction_intents_immutable
    ON public.xrpl_transaction_intents;
DROP FUNCTION IF EXISTS public.reject_xrpl_transaction_intent_mutation();

DROP TABLE IF EXISTS public.xrpl_transaction_intents;

COMMIT;
