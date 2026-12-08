-- Rule: a Bitcoin reservation keeps its identity, moves only along its lifecycle, never lowers its fencing token,
--   takes no lease once it ends and keeps its totals while active.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_bitcoin_reservation_lifecycle.
-- Without it: a stale worker's write could land after a newer one, or a reservation could claim value it never
--   held.
CREATE TRIGGER bitcoin_utxo_reservations_protect_lifecycle BEFORE UPDATE ON public.bitcoin_utxo_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_reservation_lifecycle();
COMMENT ON TRIGGER bitcoin_utxo_reservations_protect_lifecycle ON public.bitcoin_utxo_reservations IS
    'Rule: a Bitcoin reservation keeps its identity, moves only along its lifecycle, never lowers its fencing '
    'token, takes no lease once it ends and keeps its totals while active. Mechanism: re-check only: BEFORE UPDATE '
    'row trigger running protect_bitcoin_reservation_lifecycle. Without it: a stale worker''s write could land '
    'after a newer one, or a reservation could claim value it never held.';
