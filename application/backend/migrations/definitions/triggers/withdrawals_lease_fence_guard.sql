-- Rule: a payout's lease fence only grows, moves by one on each signing claim with its attempt, gives an attempt
--   back only on a code withdrawal_refund_codes names with its proof that nothing was sent, and a running lease
--   keeps its owner and never shortens.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_lease_fence.
-- Without it: a stale worker could sign after losing its lease, or a payout retry forever on refunded attempts.
CREATE TRIGGER withdrawals_lease_fence_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_lease_fence();
COMMENT ON TRIGGER withdrawals_lease_fence_guard ON public.withdrawals IS
    'Rule: a payout''s lease fence only grows, moves by one on each signing claim with its attempt, gives an '
    'attempt back only on a code withdrawal_refund_codes names with its proof that nothing was sent, and a running '
    'lease keeps its owner and never shortens. Mechanism: re-check only: BEFORE UPDATE row trigger running '
    'protect_withdrawal_lease_fence. Without it: a stale worker could sign after losing its lease, or a payout '
    'retry forever on refunded attempts.';
