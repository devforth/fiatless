-- Rule: an insert of xrpl_account_reserves reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER xrpl_account_reserves_console_notify AFTER INSERT ON public.xrpl_account_reserves FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER xrpl_account_reserves_console_notify ON public.xrpl_account_reserves IS
    'Rule: an insert of xrpl_account_reserves reaches the console''s live view. Mechanism: console: AFTER INSERT '
    'row trigger running notify_console_change. Without it: the console would show stale payouts, balances and '
    'cases until reloaded.';
