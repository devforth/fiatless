-- Rule: an insert of treasury_funding_refusals reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER treasury_funding_refusals_console_notify AFTER INSERT ON public.treasury_funding_refusals FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_funding_refusals_console_notify ON public.treasury_funding_refusals IS
    'Rule: an insert of treasury_funding_refusals reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT row trigger running notify_console_change. Without it: the console would show stale payouts, balances '
    'and cases until reloaded.';
