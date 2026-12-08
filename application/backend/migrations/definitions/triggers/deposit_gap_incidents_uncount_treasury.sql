-- Rule: a deposit gap credited from treasury funds leaves treasury_posted_balances, and returns if the credit is
--   taken back.
-- Mechanism: kept total: AFTER UPDATE OF posting_id row trigger, when ((old.posting_id IS DISTINCT FROM
--   new.posting_id)), running uncount_credited_deposit_gap.
-- Without it: the treasury's posted total would count a gap credit as treasury money.
CREATE TRIGGER deposit_gap_incidents_uncount_treasury AFTER UPDATE OF posting_id ON public.deposit_gap_incidents FOR EACH ROW WHEN ((old.posting_id IS DISTINCT FROM new.posting_id)) EXECUTE FUNCTION public.uncount_credited_deposit_gap();
COMMENT ON TRIGGER deposit_gap_incidents_uncount_treasury ON public.deposit_gap_incidents IS
    'Rule: a deposit gap credited from treasury funds leaves treasury_posted_balances, and returns if the credit is'
    ' taken back. Mechanism: kept total: AFTER UPDATE OF posting_id row trigger, when ((old.posting_id IS DISTINCT '
    'FROM new.posting_id)), running uncount_credited_deposit_gap. Without it: the treasury''s posted total would '
    'count a gap credit as treasury money.';
