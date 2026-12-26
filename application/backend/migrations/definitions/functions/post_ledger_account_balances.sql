-- Rule: ledger_account_balances counts each new posting, and in treasury_posted each of the treasury's.
-- Mechanism: kept total, per statement on ledger_postings.
-- Without it: an account's balance, which every reservation is checked against, and the treasury's, which the
--   custody check compares with the chain, would drift.
CREATE OR REPLACE FUNCTION public.post_ledger_account_balances() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    INSERT INTO public.ledger_account_balances AS balance (ledger_account_id, posted, treasury_posted)
    SELECT inserted.ledger_account_id, sum(signed.amount),
           COALESCE(sum(signed.amount) FILTER (WHERE inserted.at_treasury), 0)
      FROM inserted
     CROSS JOIN LATERAL (
           SELECT CASE inserted.direction WHEN 'credit' THEN inserted.amount ELSE -inserted.amount END AS amount) AS signed
     GROUP BY inserted.ledger_account_id
     ORDER BY 1
    ON CONFLICT (ledger_account_id) DO UPDATE
       SET posted = balance.posted + EXCLUDED.posted,
           treasury_posted = balance.treasury_posted + EXCLUDED.treasury_posted;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.post_ledger_account_balances() IS
    'Rule: ledger_account_balances counts each new posting, and in treasury_posted each of the treasury''s. '
    'Mechanism: kept total, per statement on ledger_postings. Without it: an account''s balance, which every '
    'reservation is checked against, and the treasury''s, which the custody check compares with the chain, would '
    'drift.';

REVOKE ALL ON FUNCTION public.post_ledger_account_balances() FROM PUBLIC;

-- Rule: ledger_account_balances counts each new posting, and in treasury_posted each of the treasury's.
-- Mechanism: kept total: AFTER INSERT statement trigger running post_ledger_account_balances.
-- Without it: an account's balance, which every reservation is checked against, and the treasury's, which the
--   custody check compares with the chain, would drift.
CREATE OR REPLACE TRIGGER ledger_postings_balance AFTER INSERT ON public.ledger_postings REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.post_ledger_account_balances();
COMMENT ON TRIGGER ledger_postings_balance ON public.ledger_postings IS
    'Rule: ledger_account_balances counts each new posting, and in treasury_posted each of the treasury''s. '
    'Mechanism: kept total: AFTER INSERT statement trigger running post_ledger_account_balances. Without it: an '
    'account''s balance, which every reservation is checked against, and the treasury''s, which the custody check '
    'compares with the chain, would drift.';
