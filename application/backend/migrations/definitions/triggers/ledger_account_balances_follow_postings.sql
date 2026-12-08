-- Rule: ledger_account_balances is written only by the postings it sums.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running
--   reject_direct_ledger_account_balance_write.
-- Without it: a hand edit could change a balance no posting backs.
CREATE TRIGGER ledger_account_balances_follow_postings BEFORE INSERT OR DELETE OR UPDATE ON public.ledger_account_balances FOR EACH ROW EXECUTE FUNCTION public.reject_direct_ledger_account_balance_write();
COMMENT ON TRIGGER ledger_account_balances_follow_postings ON public.ledger_account_balances IS
    'Rule: ledger_account_balances is written only by the postings it sums. Mechanism: reject: BEFORE INSERT or '
    'DELETE or UPDATE row trigger running reject_direct_ledger_account_balance_write. Without it: a hand edit could'
    ' change a balance no posting backs.';
