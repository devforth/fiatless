-- Reverts migration 41.
--
-- It REFUSES while any reservation is still active, rather than dropping the
-- tables under it. An active reservation is a claim on real coins that a signer
-- may be about to spend; dropping it would release that claim invisibly and let
-- a second transaction commit to the same outpoints.
--
-- A fully drained lane -- no active reservations -- drops cleanly, because the
-- UTXO set is derived from canonical ingestion and can be rebuilt from it.

DO $$
DECLARE
    active_reservations BIGINT;
BEGIN
    IF to_regclass('public.bitcoin_utxo_reservations') IS NULL THEN
        RETURN;
    END IF;
    SELECT count(*) INTO active_reservations
      FROM public.bitcoin_utxo_reservations
     WHERE status = 'active';
    IF active_reservations > 0 THEN
        RAISE EXCEPTION
            'cannot drop the bitcoin UTXO lane: % reservations are still active',
            active_reservations
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS trg_bitcoin_reservation_release ON bitcoin_utxo_reservations;
DROP TRIGGER IF EXISTS trg_bitcoin_reservations_lifecycle ON bitcoin_utxo_reservations;
DROP TRIGGER IF EXISTS trg_bitcoin_reservation_totals ON bitcoin_utxo_reservations;
DROP TRIGGER IF EXISTS trg_bitcoin_utxos_lifecycle ON bitcoin_utxos;
DROP TRIGGER IF EXISTS trg_bitcoin_utxos_reservation_network ON bitcoin_utxos;

DROP FUNCTION IF EXISTS public.assert_bitcoin_reservation_release();
DROP FUNCTION IF EXISTS public.protect_bitcoin_reservation_lifecycle();
DROP FUNCTION IF EXISTS public.protect_bitcoin_utxo_lifecycle();
DROP FUNCTION IF EXISTS public.assert_bitcoin_reservation_totals();
DROP FUNCTION IF EXISTS public.assert_bitcoin_utxo_reservation_network();

-- Coins first: they carry the foreign key to reservations.
DROP TABLE IF EXISTS bitcoin_utxos;
DROP TABLE IF EXISTS bitcoin_utxo_reservations;
