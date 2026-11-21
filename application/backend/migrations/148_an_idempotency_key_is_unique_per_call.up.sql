BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- An idempotency key is unique per call: a key holding only one call's scope cannot take a key another call uses.
ALTER TABLE public.idempotency_keys
    DROP CONSTRAINT uq_idempotency_keys_key,
    ADD CONSTRAINT uq_idempotency_keys_key UNIQUE (idempotency_key, operation);

COMMIT;
