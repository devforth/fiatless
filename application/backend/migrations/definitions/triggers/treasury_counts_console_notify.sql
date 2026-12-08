-- Rule: an insert of treasury_counts reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER treasury_counts_console_notify AFTER INSERT ON public.treasury_counts FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_counts_console_notify ON public.treasury_counts IS
    'Rule: an insert of treasury_counts reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';
