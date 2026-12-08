-- Rule: a Bitcoin reservation's input count and value equal the coins it holds.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   assert_bitcoin_reservation_totals.
-- Without it: a payout could be signed against coins that are not there, or pay the difference to miners as fee.
CREATE CONSTRAINT TRIGGER bitcoin_utxo_reservations_assert_totals AFTER INSERT OR UPDATE ON public.bitcoin_utxo_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_totals();
COMMENT ON TRIGGER bitcoin_utxo_reservations_assert_totals ON public.bitcoin_utxo_reservations IS
    'Rule: a Bitcoin reservation''s input count and value equal the coins it holds. Mechanism: re-check only: AFTER'
    ' INSERT or UPDATE row trigger, deferred to commit, running assert_bitcoin_reservation_totals. Without it: a '
    'payout could be signed against coins that are not there, or pay the difference to miners as fee.';
