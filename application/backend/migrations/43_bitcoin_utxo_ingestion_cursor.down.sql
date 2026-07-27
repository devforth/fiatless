BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 43 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Dropping the cursor loses only a position, and the lane rebuilds it by
-- re-walking from zero: materialising is idempotent, so no coin is lost or
-- duplicated. There is nothing here worth refusing a rollback over, unlike
-- migration 42 whose table records which coins have been signed.

DROP TRIGGER IF EXISTS bitcoin_utxo_ingestion_cursors_protect
    ON public.bitcoin_utxo_ingestion_cursors;
DROP FUNCTION IF EXISTS public.protect_bitcoin_utxo_cursor();
DROP TABLE IF EXISTS public.bitcoin_utxo_ingestion_cursors;

COMMIT;
