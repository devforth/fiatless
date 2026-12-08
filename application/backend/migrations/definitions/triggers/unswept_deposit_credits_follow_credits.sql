-- Rule: unswept_deposit_credits is written only by the credits, sweeps and policies it follows.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running
--   reject_direct_unswept_deposit_credit_write.
-- Without it: a hand edit could make the sweep planner skip or repeat a deposit.
CREATE TRIGGER unswept_deposit_credits_follow_credits BEFORE INSERT OR DELETE OR UPDATE ON public.unswept_deposit_credits FOR EACH ROW EXECUTE FUNCTION public.reject_direct_unswept_deposit_credit_write();
COMMENT ON TRIGGER unswept_deposit_credits_follow_credits ON public.unswept_deposit_credits IS
    'Rule: unswept_deposit_credits is written only by the credits, sweeps and policies it follows. Mechanism: '
    'reject: BEFORE INSERT or DELETE or UPDATE row trigger running reject_direct_unswept_deposit_credit_write. '
    'Without it: a hand edit could make the sweep planner skip or repeat a deposit.';
