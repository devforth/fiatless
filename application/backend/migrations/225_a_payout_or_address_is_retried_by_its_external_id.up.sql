BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 225 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A retry is found by its external_id, on the payout or address it made, so the stored keys and answers go.
DROP FUNCTION IF EXISTS public.protect_idempotency_key_identity() CASCADE;
DROP TABLE public.idempotency_keys;

COMMIT;
