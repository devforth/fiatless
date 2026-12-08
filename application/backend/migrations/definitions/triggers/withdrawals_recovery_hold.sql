-- Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no
--   Bitcoin sweep run takes a lease; recovery's own match of a paid payout may still settle it.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running hold_new_work_during_recovery.
-- Without it: a restored database could sign again what the lost one already sent.
CREATE TRIGGER withdrawals_recovery_hold BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();
COMMENT ON TRIGGER withdrawals_recovery_hold ON public.withdrawals IS
    'Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no '
    'Bitcoin sweep run takes a lease; recovery''s own match of a paid payout may still settle it. Mechanism: '
    're-check only: BEFORE UPDATE row trigger running hold_new_work_during_recovery. Without it: a restored '
    'database could sign again what the lost one already sent.';
