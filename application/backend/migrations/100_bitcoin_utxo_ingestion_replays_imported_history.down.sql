-- Migration 100 down — remove the Bitcoin UTXO lane's trailing replay cursor.
--
-- It REFUSES while a replay is outstanding. A row with
-- replay_position < next_position is the durable record that imported history
-- below the high-water mark has not been materialised into bitcoin_utxos yet;
-- dropping the column would discard the only statement that those outpoints are
-- still owed, and the monotonic high-water mark cannot go back to find them.
-- The deployment would look complete and the coins would be permanently
-- unspendable.
--
-- Drain the lane first (run the ingester until replay_position = next_position
-- on every row), then downgrade.
--
-- This migration locks no sweep relation, so it takes no lock on
-- public.evm_sweep_sessions: the ALTER below touches
-- bitcoin_utxo_ingestion_cursors and nothing else.

BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 100 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.bitcoin_utxo_ingestion_cursors
         WHERE replay_position < next_position
    ) THEN
        RAISE EXCEPTION
            'refusing to downgrade: Bitcoin imported history is not materialised into bitcoin_utxos yet'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

ALTER TABLE public.bitcoin_utxo_ingestion_cursors
    DROP CONSTRAINT IF EXISTS ck_bitcoin_utxo_cursors_replay;
ALTER TABLE public.bitcoin_utxo_ingestion_cursors
    DROP COLUMN IF EXISTS replay_position;

COMMIT;
