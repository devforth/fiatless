-- Rule: a Bitcoin reservation signed by a payout intent is released only once its coins went to another spend or
--   paid the payout, and one signed by a sweep intent only once no version it signed can land.
-- Mechanism: reject: BEFORE UPDATE row trigger running reject_release_of_signed_bitcoin_reservation.
-- Without it: coins a signed transaction spends could be reserved again and spent twice.
CREATE TRIGGER bitcoin_utxo_reservations_block_signed_release BEFORE UPDATE ON public.bitcoin_utxo_reservations FOR EACH ROW EXECUTE FUNCTION public.reject_release_of_signed_bitcoin_reservation();
COMMENT ON TRIGGER bitcoin_utxo_reservations_block_signed_release ON public.bitcoin_utxo_reservations IS
    'Rule: a Bitcoin reservation signed by a payout intent is released only once its coins went to another spend or'
    ' paid the payout, and one signed by a sweep intent only once no version it signed can land. Mechanism: reject:'
    ' BEFORE UPDATE row trigger running reject_release_of_signed_bitcoin_reservation. Without it: coins a signed '
    'transaction spends could be reserved again and spent twice.';
