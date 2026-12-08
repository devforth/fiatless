-- Rule: an insert of wallet_meta reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER wallet_meta_console_notify AFTER INSERT ON public.wallet_meta FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER wallet_meta_console_notify ON public.wallet_meta IS
    'Rule: an insert of wallet_meta reaches the console''s live view. Mechanism: console: AFTER INSERT row trigger '
    'running notify_console_change. Without it: the console would show stale payouts, balances and cases until '
    'reloaded.';
