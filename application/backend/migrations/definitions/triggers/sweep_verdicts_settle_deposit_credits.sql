-- Rule: a zero-balance or below-threshold sweep verdict settles the credits before it; a verdict that changes or
--   goes refreshes them.
-- Mechanism: kept total: AFTER INSERT or DELETE or UPDATE row trigger running
--   settle_credits_of_changed_sweep_verdict.
-- Without it: the planner would keep offering credits it already judged not worth sweeping, or forget ones it
--   should.
CREATE TRIGGER sweep_verdicts_settle_deposit_credits AFTER INSERT OR DELETE OR UPDATE ON public.sweep_verdicts FOR EACH ROW EXECUTE FUNCTION public.settle_credits_of_changed_sweep_verdict();
COMMENT ON TRIGGER sweep_verdicts_settle_deposit_credits ON public.sweep_verdicts IS
    'Rule: a zero-balance or below-threshold sweep verdict settles the credits before it; a verdict that changes or'
    ' goes refreshes them. Mechanism: kept total: AFTER INSERT or DELETE or UPDATE row trigger running '
    'settle_credits_of_changed_sweep_verdict. Without it: the planner would keep offering credits it already judged'
    ' not worth sweeping, or forget ones it should.';
