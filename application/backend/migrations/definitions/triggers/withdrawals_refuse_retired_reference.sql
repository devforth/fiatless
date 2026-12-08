-- Rule: a payout reference retired by a network's start-over is never used again.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when ((new.external_id IS NOT NULL)), running
--   validate_new_withdrawal_reference.
-- Without it: a merchant retry after a start-over could create a second payout for one reference.
CREATE TRIGGER withdrawals_refuse_retired_reference BEFORE INSERT ON public.withdrawals FOR EACH ROW WHEN ((new.external_id IS NOT NULL)) EXECUTE FUNCTION public.validate_new_withdrawal_reference();
COMMENT ON TRIGGER withdrawals_refuse_retired_reference ON public.withdrawals IS
    'Rule: a payout reference retired by a network''s start-over is never used again. Mechanism: re-check only: '
    'BEFORE INSERT row trigger, when ((new.external_id IS NOT NULL)), running validate_new_withdrawal_reference. '
    'Without it: a merchant retry after a start-over could create a second payout for one reference.';
