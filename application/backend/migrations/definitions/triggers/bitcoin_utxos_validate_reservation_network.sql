-- Rule: a Bitcoin coin is reserved only by an existing, active reservation of its own network.
-- Mechanism: row lock: BEFORE INSERT or UPDATE row trigger running validate_bitcoin_utxo_reservation_network.
-- Without it: a signer could select a coin of another network, or one a finished reservation holds forever.
CREATE TRIGGER bitcoin_utxos_validate_reservation_network BEFORE INSERT OR UPDATE ON public.bitcoin_utxos FOR EACH ROW EXECUTE FUNCTION public.validate_bitcoin_utxo_reservation_network();
COMMENT ON TRIGGER bitcoin_utxos_validate_reservation_network ON public.bitcoin_utxos IS
    'Rule: a Bitcoin coin is reserved only by an existing, active reservation of its own network. Mechanism: row '
    'lock: BEFORE INSERT or UPDATE row trigger running validate_bitcoin_utxo_reservation_network. Without it: a '
    'signer could select a coin of another network, or one a finished reservation holds forever.';
