-- Rule: an active Bitcoin reservation's input count and value equal the coins it holds, and one that ended holds none.
-- Mechanism: re-check only, deferred to commit: sums the coins reserved by it.
-- Without it: a payout could be signed against coins that are not there, or pay the difference to miners as fee, and
--   a coin could stay reserved by a reservation nobody will spend or release.
CREATE OR REPLACE FUNCTION public.assert_bitcoin_reservation_totals() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    held_count INTEGER;
    held_sat BIGINT;
BEGIN
    SELECT count(*), COALESCE(sum(coin.amount_sat), 0)
      INTO held_count, held_sat
      FROM public.bitcoin_utxos AS coin
     WHERE coin.reserved_by_reservation_id = NEW.id;
    IF NEW.status = 'active' AND (held_count <> NEW.input_count OR held_sat <> NEW.reserved_amount_sat) THEN
        RAISE EXCEPTION 'a bitcoin reservation claims % coins of % sat but holds % of %',
            NEW.input_count, NEW.reserved_amount_sat, held_count, held_sat
            USING ERRCODE = '23514';
    ELSIF NEW.status <> 'active' AND held_count > 0 THEN
        RAISE EXCEPTION 'a % bitcoin reservation still holds % coins', NEW.status, held_count
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.assert_bitcoin_reservation_totals() IS
    'Rule: an active Bitcoin reservation''s input count and value equal the coins it holds, and one that ended holds '
    'none. Mechanism: re-check only, deferred to commit: sums the coins reserved by it. Without it: a payout could be '
    'signed against coins that are not there, or pay the difference to miners as fee, and a coin could stay reserved '
    'by a reservation nobody will spend or release.';

REVOKE ALL ON FUNCTION public.assert_bitcoin_reservation_totals() FROM PUBLIC;

-- Rule: an active Bitcoin reservation's input count and value equal the coins it holds, and one that ended holds none.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   assert_bitcoin_reservation_totals.
-- Without it: a payout could be signed against coins that are not there, or pay the difference to miners as fee, and
--   a coin could stay reserved by a reservation nobody will spend or release.
DROP TRIGGER IF EXISTS bitcoin_utxo_reservations_assert_totals ON public.bitcoin_utxo_reservations;
CREATE CONSTRAINT TRIGGER bitcoin_utxo_reservations_assert_totals AFTER INSERT OR UPDATE ON public.bitcoin_utxo_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_totals();
COMMENT ON TRIGGER bitcoin_utxo_reservations_assert_totals ON public.bitcoin_utxo_reservations IS
    'Rule: an active Bitcoin reservation''s input count and value equal the coins it holds, and one that ended holds '
    'none. Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running '
    'assert_bitcoin_reservation_totals. Without it: a payout could be signed against coins that are not there, or pay '
    'the difference to miners as fee, and a coin could stay reserved by a reservation nobody will spend or release.';
