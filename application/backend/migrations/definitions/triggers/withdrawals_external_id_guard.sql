-- Rule: a payout keeps its merchant reference.
-- Mechanism: re-check only: BEFORE UPDATE OF external_id row trigger, when (((new.external_id)::text IS DISTINCT
--   FROM (old.external_id)::text)), running protect_withdrawal_external_id.
-- Without it: a merchant's retry could match another payout.
CREATE TRIGGER withdrawals_external_id_guard BEFORE UPDATE OF external_id ON public.withdrawals FOR EACH ROW WHEN (((new.external_id)::text IS DISTINCT FROM (old.external_id)::text)) EXECUTE FUNCTION public.protect_withdrawal_external_id();
COMMENT ON TRIGGER withdrawals_external_id_guard ON public.withdrawals IS
    'Rule: a payout keeps its merchant reference. Mechanism: re-check only: BEFORE UPDATE OF external_id row '
    'trigger, when (((new.external_id)::text IS DISTINCT FROM (old.external_id)::text)), running '
    'protect_withdrawal_external_id. Without it: a merchant''s retry could match another payout.';
