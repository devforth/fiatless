-- Rule: every status a merchant payout reaches, but signing, is announced once, in the transaction that wrote it.
-- Mechanism: kept total: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   append_withdrawal_lifecycle_event.
-- Without it: a payout could change status with no webhook, or announce one status twice.
CREATE CONSTRAINT TRIGGER withdrawals_lifecycle_outbox AFTER INSERT OR UPDATE ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.append_withdrawal_lifecycle_event();
COMMENT ON TRIGGER withdrawals_lifecycle_outbox ON public.withdrawals IS
    'Rule: every status a merchant payout reaches, but signing, is announced once, in the transaction that wrote '
    'it. Mechanism: kept total: AFTER INSERT or UPDATE row trigger, deferred to commit, running '
    'append_withdrawal_lifecycle_event. Without it: a payout could change status with no webhook, or announce one '
    'status twice.';
