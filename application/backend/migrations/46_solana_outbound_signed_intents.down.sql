BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $migration$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 46 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$migration$;

-- Solana has no nonce, so this table is the only thing standing between one
-- withdrawal and two independently includable transactions. Dropping it while any
-- intent exists loses the record of which blockhash windows are still open.
DO $migration$
DECLARE
    intent_count BIGINT;
BEGIN
    SELECT count(*) INTO intent_count FROM public.solana_transaction_intents;
    IF intent_count > 0 THEN
        RAISE EXCEPTION
            'refusing to roll back migration 46: % Solana transaction intents exist, and Solana has no nonce to fall back on',
            intent_count
            USING ERRCODE = '55000';
    END IF;
END;
$migration$;

DROP TRIGGER IF EXISTS solana_transaction_intents_validate
    ON public.solana_transaction_intents;
DROP FUNCTION IF EXISTS public.validate_new_solana_transaction_intent();

DROP TRIGGER IF EXISTS solana_transaction_intents_immutable
    ON public.solana_transaction_intents;
DROP FUNCTION IF EXISTS public.reject_solana_transaction_intent_mutation();

DROP TABLE IF EXISTS public.solana_transaction_intents;

COMMIT;
