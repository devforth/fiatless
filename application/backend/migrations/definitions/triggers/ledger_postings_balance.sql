-- Rule: ledger_account_balances counts each new posting.
-- Mechanism: kept total: AFTER INSERT statement trigger running post_ledger_account_balances.
-- Without it: an account's balance, which every reservation is checked against, would drift.
CREATE TRIGGER ledger_postings_balance AFTER INSERT ON public.ledger_postings REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.post_ledger_account_balances();
COMMENT ON TRIGGER ledger_postings_balance ON public.ledger_postings IS
    'Rule: ledger_account_balances counts each new posting. Mechanism: kept total: AFTER INSERT statement trigger '
    'running post_ledger_account_balances. Without it: an account''s balance, which every reservation is checked '
    'against, would drift.';
