BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 70 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rolling back returns the consolidation lane to sending before it records: no
-- exact bytes to re-send, and no durable difference between "signed" and "sent,
-- outcome unknown".

DROP TRIGGER bitcoin_sweep_broadcast_attempts_identity_guard
    ON public.bitcoin_sweep_broadcast_attempts;
DROP TRIGGER bitcoin_sweep_broadcast_attempts_insert_guard
    ON public.bitcoin_sweep_broadcast_attempts;
DROP FUNCTION public.protect_bitcoin_sweep_broadcast_attempt();
DROP FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt();
DROP TABLE public.bitcoin_sweep_broadcast_attempts;

ALTER TABLE public.bitcoin_sweep_intents
    DROP CONSTRAINT ck_bitcoin_sweep_intents_exact_bytes;
ALTER TABLE public.bitcoin_sweep_intents
    DROP COLUMN signed_transaction_sha256,
    DROP COLUMN signed_transaction_bytes;

COMMIT;
