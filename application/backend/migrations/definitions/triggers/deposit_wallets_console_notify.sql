-- Rule: an insert of deposit_wallets reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER deposit_wallets_console_notify AFTER INSERT ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER deposit_wallets_console_notify ON public.deposit_wallets IS
    'Rule: an insert of deposit_wallets reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';
