-- Rule: treasury_posted_balances counts each new posting whose root the treasury takes, a reversal by the root it
--   reverses, and no gap credit.
-- Mechanism: kept total: AFTER INSERT statement trigger running count_treasury_posted_balances.
-- Without it: the treasury's posted balance, which the custody check compares with the chain, would drift.
CREATE TRIGGER ledger_postings_treasury_balance AFTER INSERT ON public.ledger_postings REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.count_treasury_posted_balances();
COMMENT ON TRIGGER ledger_postings_treasury_balance ON public.ledger_postings IS
    'Rule: treasury_posted_balances counts each new posting whose root the treasury takes, a reversal by the root '
    'it reverses, and no gap credit. Mechanism: kept total: AFTER INSERT statement trigger running '
    'count_treasury_posted_balances. Without it: the treasury''s posted balance, which the custody check compares '
    'with the chain, would drift.';
