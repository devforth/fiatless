-- Rule: a payout's approval is recorded once, and only an approval queues a payout that waits for one.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_approval.
-- Without it: a payout held for approval could be sent unapproved.
CREATE TRIGGER withdrawals_approval_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_approval();
COMMENT ON TRIGGER withdrawals_approval_guard ON public.withdrawals IS
    'Rule: a payout''s approval is recorded once, and only an approval queues a payout that waits for one. '
    'Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_approval. Without it: a payout '
    'held for approval could be sent unapproved.';
