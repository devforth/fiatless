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

DROP TRIGGER IF EXISTS xrpl_transaction_intents_immutable
    ON public.xrpl_transaction_intents;
DROP FUNCTION IF EXISTS public.reject_xrpl_transaction_intent_mutation();

DROP TABLE IF EXISTS public.xrpl_transaction_intents;

COMMIT;
