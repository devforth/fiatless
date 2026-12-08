-- Rule: an insert of chain_transactions reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER chain_transactions_console_notify AFTER INSERT ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_transactions_console_notify ON public.chain_transactions IS
    'Rule: an insert of chain_transactions reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';
