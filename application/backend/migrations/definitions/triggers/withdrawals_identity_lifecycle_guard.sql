-- Rule: a payout keeps its identity, moves only along its lifecycle, ends immutable, and returns from broadcast to
--   the queue only on its family's proof that its signed bytes can never land.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_identity_and_lifecycle.
-- Without it: a payout could be sent twice: requeued while its first transaction can still confirm.
CREATE TRIGGER withdrawals_identity_lifecycle_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_identity_and_lifecycle();
COMMENT ON TRIGGER withdrawals_identity_lifecycle_guard ON public.withdrawals IS
    'Rule: a payout keeps its identity, moves only along its lifecycle, ends immutable, and returns from broadcast '
    'to the queue only on its family''s proof that its signed bytes can never land. Mechanism: re-check only: '
    'BEFORE UPDATE row trigger running protect_withdrawal_identity_and_lifecycle. Without it: a payout could be '
    'sent twice: requeued while its first transaction can still confirm.';
