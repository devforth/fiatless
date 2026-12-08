-- Rule: a gas top-up commits only together with the sweep that waits on it.
-- Mechanism: re-check only: AFTER INSERT row trigger, deferred to commit,, when (((new.kind)::text =
--   'gas_top_up'::text)), running assert_gas_top_up_has_its_sweep.
-- Without it: the treasury could pay gas to an address no sweep then empties.
CREATE CONSTRAINT TRIGGER withdrawals_gas_top_up_sweep_guard AFTER INSERT ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (((new.kind)::text = 'gas_top_up'::text)) EXECUTE FUNCTION public.assert_gas_top_up_has_its_sweep();
COMMENT ON TRIGGER withdrawals_gas_top_up_sweep_guard ON public.withdrawals IS
    'Rule: a gas top-up commits only together with the sweep that waits on it. Mechanism: re-check only: AFTER '
    'INSERT row trigger, deferred to commit,, when (((new.kind)::text = ''gas_top_up''::text)), running '
    'assert_gas_top_up_has_its_sweep. Without it: the treasury could pay gas to an address no sweep then empties.';
