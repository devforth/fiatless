-- Rule: a confirmed sweep settles the credits its deposit wallet received before it was created; any other sweep
--   change refreshes that wallet's credits.
-- Mechanism: kept total: AFTER UPDATE OF status row trigger, when ((((new.kind)::text = 'sweep'::text) AND
--   (((old.status)::text = 'confirmed'::text) IS DISTINCT FROM ((new.status)::text = 'confirmed'::text)))), running
--   settle_credits_of_changed_sweep.
-- Without it: swept deposits would stay listed as owed and be swept again.
CREATE TRIGGER withdrawals_settle_deposit_credits AFTER UPDATE OF status ON public.withdrawals FOR EACH ROW WHEN ((((new.kind)::text = 'sweep'::text) AND (((old.status)::text = 'confirmed'::text) IS DISTINCT FROM ((new.status)::text = 'confirmed'::text)))) EXECUTE FUNCTION public.settle_credits_of_changed_sweep();
COMMENT ON TRIGGER withdrawals_settle_deposit_credits ON public.withdrawals IS
    'Rule: a confirmed sweep settles the credits its deposit wallet received before it was created; any other sweep'
    ' change refreshes that wallet''s credits. Mechanism: kept total: AFTER UPDATE OF status row trigger, when '
    '((((new.kind)::text = ''sweep''::text) AND (((old.status)::text = ''confirmed''::text) IS DISTINCT FROM '
    '((new.status)::text = ''confirmed''::text)))), running settle_credits_of_changed_sweep. Without it: swept '
    'deposits would stay listed as owed and be swept again.';
