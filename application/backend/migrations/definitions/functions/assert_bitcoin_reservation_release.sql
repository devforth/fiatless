-- Rule: a Bitcoin reservation that ends holds no coin.
-- Mechanism: re-check only, deferred to commit: counts the coins still reserved by it.
-- Without it: a coin could stay reserved by a reservation nobody will spend or release, and never be spent again.
CREATE OR REPLACE FUNCTION public.assert_bitcoin_reservation_release() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    still_held INTEGER;
BEGIN
    IF NEW.status = 'active' THEN
        RETURN NEW;
    END IF;
    SELECT count(*) INTO still_held
      FROM public.bitcoin_utxos AS utxo
     WHERE utxo.reserved_by_reservation_id = NEW.id;
    IF still_held > 0 THEN
        RAISE EXCEPTION
            'a % bitcoin reservation still holds % coins',
            NEW.status, still_held
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.assert_bitcoin_reservation_release() IS
    'Rule: a Bitcoin reservation that ends holds no coin. Mechanism: re-check only, deferred to commit: counts the '
    'coins still reserved by it. Without it: a coin could stay reserved by a reservation nobody will spend or '
    'release, and never be spent again.';

REVOKE ALL ON FUNCTION public.assert_bitcoin_reservation_release() FROM PUBLIC;

-- Rule: a Bitcoin reservation that ends holds no coin.
-- Mechanism: re-check only: AFTER UPDATE row trigger, deferred to commit, running
--   assert_bitcoin_reservation_release.
-- Without it: a coin could stay reserved by a reservation nobody will spend or release, and never be spent again.
DROP TRIGGER IF EXISTS bitcoin_utxo_reservations_assert_release ON public.bitcoin_utxo_reservations;
CREATE CONSTRAINT TRIGGER bitcoin_utxo_reservations_assert_release AFTER UPDATE ON public.bitcoin_utxo_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_release();
COMMENT ON TRIGGER bitcoin_utxo_reservations_assert_release ON public.bitcoin_utxo_reservations IS
    'Rule: a Bitcoin reservation that ends holds no coin. Mechanism: re-check only: AFTER UPDATE row trigger, '
    'deferred to commit, running assert_bitcoin_reservation_release. Without it: a coin could stay reserved by a '
    'reservation nobody will spend or release, and never be spent again.';
