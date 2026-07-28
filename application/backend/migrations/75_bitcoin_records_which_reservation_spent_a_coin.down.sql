BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 75 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rolling back erases the record of which reservation each coin was spent under.
-- The settlement query that reads it must be rolled back with it, or Bitcoin
-- withdrawals stop settling entirely rather than settling once.

-- Migration 41's body, verbatim: without the column there is nothing to protect.
CREATE OR REPLACE FUNCTION public.protect_bitcoin_utxo_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    -- The outpoint is the identity and is immutable. Rewriting it would move a
    -- reservation onto a different coin without any status changing.
    IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.txid IS DISTINCT FROM OLD.txid OR
       NEW.vout IS DISTINCT FROM OLD.vout OR
       NEW.amount_sat IS DISTINCT FROM OLD.amount_sat OR
       NEW.script_pubkey IS DISTINCT FROM OLD.script_pubkey OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.observed_block_id IS DISTINCT FROM OLD.observed_block_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id THEN
        RAISE EXCEPTION 'bitcoin UTXO identity and value are immutable'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'available' AND NEW.status = 'reserved') OR
        (OLD.status = 'reserved'  AND NEW.status = 'available') OR
        (OLD.status = 'reserved'  AND NEW.status = 'spent') OR
        -- A coin can be spent while merely available: another party may control
        -- a co-signed script, and canonical ingestion is the authority on what
        -- actually happened regardless of what we reserved.
        (OLD.status = 'available' AND NEW.status = 'spent')
    ) THEN
        RAISE EXCEPTION 'invalid bitcoin UTXO status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    -- Spent is terminal. A spent coin returning to available would be offered
    -- to a signer as fundable money that no longer exists.
    IF OLD.status = 'spent' AND NEW.status <> 'spent' THEN
        RAISE EXCEPTION 'a spent bitcoin UTXO cannot be un-spent'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

DROP INDEX public.idx_bitcoin_utxos_spent_reservation;

ALTER TABLE public.bitcoin_utxos
    DROP CONSTRAINT ck_bitcoin_utxos_spend_attribution;

ALTER TABLE public.bitcoin_utxos
    DROP COLUMN spent_by_reservation_id;

COMMIT;
