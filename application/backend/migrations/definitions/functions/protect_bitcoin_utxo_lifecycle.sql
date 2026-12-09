-- Rule: a Bitcoin coin keeps its outpoint and value, moves only along its lifecycle, is never un-spent, and keeps
--   the reservation it was spent under.
-- Mechanism: re-check only, before the update.
-- Without it: a spent coin could be offered to a signer again, or a reservation moved onto another coin.
CREATE OR REPLACE FUNCTION public.protect_bitcoin_utxo_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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

    -- Which reservation spent the coin is settled the moment it is spent.
    IF OLD.spent_by_reservation_id IS NOT NULL AND
       NEW.spent_by_reservation_id IS DISTINCT FROM OLD.spent_by_reservation_id THEN
        RAISE EXCEPTION 'the reservation a spent bitcoin UTXO was spent under is immutable'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_bitcoin_utxo_lifecycle() IS
    'Rule: a Bitcoin coin keeps its outpoint and value, moves only along its lifecycle, is never un-spent, and '
    'keeps the reservation it was spent under. Mechanism: re-check only, before the update. Without it: a spent '
    'coin could be offered to a signer again, or a reservation moved onto another coin.';

REVOKE ALL ON FUNCTION public.protect_bitcoin_utxo_lifecycle() FROM PUBLIC;

-- Rule: a Bitcoin coin keeps its outpoint and value, moves only along its lifecycle, is never un-spent, and keeps
--   the reservation it was spent under.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_bitcoin_utxo_lifecycle.
-- Without it: a spent coin could be offered to a signer again, or a reservation moved onto another coin.
CREATE OR REPLACE TRIGGER bitcoin_utxos_protect_lifecycle BEFORE UPDATE ON public.bitcoin_utxos FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_utxo_lifecycle();
COMMENT ON TRIGGER bitcoin_utxos_protect_lifecycle ON public.bitcoin_utxos IS
    'Rule: a Bitcoin coin keeps its outpoint and value, moves only along its lifecycle, is never un-spent, and '
    'keeps the reservation it was spent under. Mechanism: re-check only: BEFORE UPDATE row trigger running '
    'protect_bitcoin_utxo_lifecycle. Without it: a spent coin could be offered to a signer again, or a reservation '
    'moved onto another coin.';
