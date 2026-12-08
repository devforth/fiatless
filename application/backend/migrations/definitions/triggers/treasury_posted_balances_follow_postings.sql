-- Rule: treasury_posted_balances is written only by the postings it sums.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running
--   reject_direct_treasury_posted_balance_write.
-- Without it: a hand edit could hide a custody gap from the check that compares it with the chain.
CREATE TRIGGER treasury_posted_balances_follow_postings BEFORE INSERT OR DELETE OR UPDATE ON public.treasury_posted_balances FOR EACH ROW EXECUTE FUNCTION public.reject_direct_treasury_posted_balance_write();
COMMENT ON TRIGGER treasury_posted_balances_follow_postings ON public.treasury_posted_balances IS
    'Rule: treasury_posted_balances is written only by the postings it sums. Mechanism: reject: BEFORE INSERT or '
    'DELETE or UPDATE row trigger running reject_direct_treasury_posted_balance_write. Without it: a hand edit '
    'could hide a custody gap from the check that compares it with the chain.';
