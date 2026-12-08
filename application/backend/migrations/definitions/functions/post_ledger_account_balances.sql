-- Rule: ledger_account_balances counts each new posting.
-- Mechanism: kept total, per statement on ledger_postings.
-- Without it: an account's balance, which every reservation is checked against, would drift.
CREATE OR REPLACE FUNCTION public.post_ledger_account_balances() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    INSERT INTO public.ledger_account_balances AS balance (ledger_account_id, posted)
    SELECT inserted.ledger_account_id,
           sum(CASE inserted.direction WHEN 'credit' THEN inserted.amount ELSE -inserted.amount END)
      FROM inserted
     GROUP BY inserted.ledger_account_id
     ORDER BY 1
    ON CONFLICT (ledger_account_id) DO UPDATE SET posted = balance.posted + EXCLUDED.posted;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.post_ledger_account_balances() IS
    'Rule: ledger_account_balances counts each new posting. Mechanism: kept total, per statement on '
    'ledger_postings. Without it: an account''s balance, which every reservation is checked against, would drift.';

REVOKE ALL ON FUNCTION public.post_ledger_account_balances() FROM PUBLIC;
