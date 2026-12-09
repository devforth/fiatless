-- Rule: a Bitcoin reservation's input count and value equal the coins it holds.
-- Mechanism: re-check only, deferred to commit: sums the coins reserved by it.
-- Without it: a payout could be signed against coins that are not there, or pay the difference to miners as fee.
CREATE OR REPLACE FUNCTION public.assert_bitcoin_reservation_totals() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    actual_count INTEGER;
    actual_amount BIGINT;
BEGIN
    IF NEW.status <> 'active' THEN
        RETURN NEW;
    END IF;
    SELECT count(*), COALESCE(sum(utxo.amount_sat), 0)
      INTO actual_count, actual_amount
      FROM public.bitcoin_utxos AS utxo
     WHERE utxo.reserved_by_reservation_id = NEW.id
       AND utxo.status = 'reserved';
    IF actual_count IS DISTINCT FROM NEW.input_count THEN
        RAISE EXCEPTION
            'bitcoin reservation claims % inputs but holds %',
            NEW.input_count, actual_count
            USING ERRCODE = '23514';
    END IF;
    -- The denormalised total is what a solvency check reads. If it could exceed
    -- the real sum, a withdrawal would be signed against coins that are not
    -- there; if it could fall short, change would be miscomputed and the
    -- difference paid to miners as fee.
    IF actual_amount IS DISTINCT FROM NEW.reserved_amount_sat THEN
        RAISE EXCEPTION
            'bitcoin reservation claims % sat but holds %',
            NEW.reserved_amount_sat, actual_amount
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.assert_bitcoin_reservation_totals() IS
    'Rule: a Bitcoin reservation''s input count and value equal the coins it holds. Mechanism: re-check only, '
    'deferred to commit: sums the coins reserved by it. Without it: a payout could be signed against coins that are'
    ' not there, or pay the difference to miners as fee.';

REVOKE ALL ON FUNCTION public.assert_bitcoin_reservation_totals() FROM PUBLIC;

-- Rule: a Bitcoin reservation's input count and value equal the coins it holds.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   assert_bitcoin_reservation_totals.
-- Without it: a payout could be signed against coins that are not there, or pay the difference to miners as fee.
DROP TRIGGER IF EXISTS bitcoin_utxo_reservations_assert_totals ON public.bitcoin_utxo_reservations;
CREATE CONSTRAINT TRIGGER bitcoin_utxo_reservations_assert_totals AFTER INSERT OR UPDATE ON public.bitcoin_utxo_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_totals();
COMMENT ON TRIGGER bitcoin_utxo_reservations_assert_totals ON public.bitcoin_utxo_reservations IS
    'Rule: a Bitcoin reservation''s input count and value equal the coins it holds. Mechanism: re-check only: AFTER'
    ' INSERT or UPDATE row trigger, deferred to commit, running assert_bitcoin_reservation_totals. Without it: a '
    'payout could be signed against coins that are not there, or pay the difference to miners as fee.';
