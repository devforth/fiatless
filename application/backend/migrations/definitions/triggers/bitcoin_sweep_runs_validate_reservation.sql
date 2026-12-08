-- Rule: a Bitcoin sweep run names an existing consolidation reservation of its own network.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE row trigger running validate_bitcoin_sweep_run_reservation.
-- Without it: a consolidation could spend coins reserved for a payout, or another network's.
CREATE TRIGGER bitcoin_sweep_runs_validate_reservation BEFORE INSERT OR UPDATE ON public.bitcoin_sweep_runs FOR EACH ROW EXECUTE FUNCTION public.validate_bitcoin_sweep_run_reservation();
COMMENT ON TRIGGER bitcoin_sweep_runs_validate_reservation ON public.bitcoin_sweep_runs IS
    'Rule: a Bitcoin sweep run names an existing consolidation reservation of its own network. Mechanism: re-check '
    'only: BEFORE INSERT or UPDATE row trigger running validate_bitcoin_sweep_run_reservation. Without it: a '
    'consolidation could spend coins reserved for a payout, or another network''s.';
