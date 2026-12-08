-- Rule: an insert of withdrawals reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger, when (((new.kind)::text <> 'payout'::text)), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER withdrawals_internal_move_console_notify AFTER INSERT ON public.withdrawals FOR EACH ROW WHEN (((new.kind)::text <> 'payout'::text)) EXECUTE FUNCTION public.notify_console_change('internal_moves');
COMMENT ON TRIGGER withdrawals_internal_move_console_notify ON public.withdrawals IS
    'Rule: an insert of withdrawals reaches the console''s live view. Mechanism: console: AFTER INSERT row trigger,'
    ' when (((new.kind)::text <> ''payout''::text)), running notify_console_change. Without it: the console would '
    'show stale payouts, balances and cases until reloaded.';
