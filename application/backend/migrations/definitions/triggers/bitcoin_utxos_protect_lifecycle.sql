-- Rule: a Bitcoin coin keeps its outpoint and value, moves only along its lifecycle, is never un-spent, and keeps
--   the reservation it was spent under.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_bitcoin_utxo_lifecycle.
-- Without it: a spent coin could be offered to a signer again, or a reservation moved onto another coin.
CREATE TRIGGER bitcoin_utxos_protect_lifecycle BEFORE UPDATE ON public.bitcoin_utxos FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_utxo_lifecycle();
COMMENT ON TRIGGER bitcoin_utxos_protect_lifecycle ON public.bitcoin_utxos IS
    'Rule: a Bitcoin coin keeps its outpoint and value, moves only along its lifecycle, is never un-spent, and '
    'keeps the reservation it was spent under. Mechanism: re-check only: BEFORE UPDATE row trigger running '
    'protect_bitcoin_utxo_lifecycle. Without it: a spent coin could be offered to a signer again, or a reservation '
    'moved onto another coin.';
