BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 42 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Rolling back drops the binding between a signed Bitcoin transaction and the
-- coins it spends, and with it the guard that stops those coins being handed
-- back while the signed bytes are still valid. Refuse while any intent exists:
-- after this migration is gone nothing records which reservations were signed,
-- so the hazard becomes invisible rather than absent.
DO $$
DECLARE
    intent_count BIGINT;
BEGIN
    SELECT count(*) INTO intent_count FROM public.bitcoin_transaction_intents;
    IF intent_count > 0 THEN
        RAISE EXCEPTION
            'refusing to roll back migration 42: % Bitcoin transaction intents exist, and dropping them loses the record of which reserved coins have already been signed',
            intent_count
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS bitcoin_reservations_reject_signed_release
    ON public.bitcoin_utxo_reservations;
DROP FUNCTION IF EXISTS public.reject_release_of_signed_bitcoin_reservation();

DROP TRIGGER IF EXISTS bitcoin_transaction_intents_validate
    ON public.bitcoin_transaction_intents;
DROP FUNCTION IF EXISTS public.validate_new_bitcoin_transaction_intent();

DROP TRIGGER IF EXISTS bitcoin_transaction_intents_immutable
    ON public.bitcoin_transaction_intents;
DROP FUNCTION IF EXISTS public.reject_bitcoin_transaction_intent_mutation();

DROP TABLE IF EXISTS public.bitcoin_transaction_intents;

COMMIT;
