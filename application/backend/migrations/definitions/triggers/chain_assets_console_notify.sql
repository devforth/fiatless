-- Rule: an insert or an update of chain_assets reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER chain_assets_console_notify AFTER INSERT OR UPDATE ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_assets_console_notify ON public.chain_assets IS
    'Rule: an insert or an update of chain_assets reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show stale payouts, '
    'balances and cases until reloaded.';
