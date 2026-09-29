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

-- An outcome belongs to an inclusion: a reverted transaction re-included in a block takes that block's.
CREATE OR REPLACE FUNCTION public.protect_chain_transaction_receipt_outcome() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.succeeded IS NOT NULL AND
       NEW.succeeded IS DISTINCT FROM OLD.succeeded AND
       NOT (OLD.state = 'reverted' AND NEW.state = 'detected' AND
            NEW.succeeded IS NOT NULL AND NEW.inclusion_block_hash IS NOT NULL) THEN
        RAISE EXCEPTION 'known chain transaction receipt outcome is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
