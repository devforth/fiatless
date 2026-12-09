-- Rule: ledger_account_balances is written only by the postings it sums.
-- Mechanism: reject, unless the write comes from its kept-total trigger.
-- Without it: a hand edit could change a balance no posting backs.
CREATE OR REPLACE FUNCTION public.reject_direct_ledger_account_balance_write() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' OR pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION 'a ledger account balance is written only by the postings it sums'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.reject_direct_ledger_account_balance_write() IS
    'Rule: ledger_account_balances is written only by the postings it sums. Mechanism: reject, unless the write '
    'comes from its kept-total trigger. Without it: a hand edit could change a balance no posting backs.';

REVOKE ALL ON FUNCTION public.reject_direct_ledger_account_balance_write() FROM PUBLIC;

-- Rule: ledger_account_balances is written only by the postings it sums.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running
--   reject_direct_ledger_account_balance_write.
-- Without it: a hand edit could change a balance no posting backs.
CREATE OR REPLACE TRIGGER ledger_account_balances_follow_postings BEFORE INSERT OR DELETE OR UPDATE ON public.ledger_account_balances FOR EACH ROW EXECUTE FUNCTION public.reject_direct_ledger_account_balance_write();
COMMENT ON TRIGGER ledger_account_balances_follow_postings ON public.ledger_account_balances IS
    'Rule: ledger_account_balances is written only by the postings it sums. Mechanism: reject: BEFORE INSERT or '
    'DELETE or UPDATE row trigger running reject_direct_ledger_account_balance_write. Without it: a hand edit could'
    ' change a balance no posting backs.';
