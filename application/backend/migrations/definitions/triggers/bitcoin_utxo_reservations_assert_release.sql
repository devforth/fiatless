-- Rule: a Bitcoin reservation that ends holds no coin.
-- Mechanism: re-check only: AFTER UPDATE row trigger, deferred to commit, running
--   assert_bitcoin_reservation_release.
-- Without it: a coin could stay reserved by a reservation nobody will spend or release, and never be spent again.
CREATE CONSTRAINT TRIGGER bitcoin_utxo_reservations_assert_release AFTER UPDATE ON public.bitcoin_utxo_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_release();
COMMENT ON TRIGGER bitcoin_utxo_reservations_assert_release ON public.bitcoin_utxo_reservations IS
    'Rule: a Bitcoin reservation that ends holds no coin. Mechanism: re-check only: AFTER UPDATE row trigger, '
    'deferred to commit, running assert_bitcoin_reservation_release. Without it: a coin could stay reserved by a '
    'reservation nobody will spend or release, and never be spent again.';
