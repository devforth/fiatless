-- Rule: an insert or a delete or an update of chain_sweep_policies reaches the console's live view.
-- Mechanism: console: AFTER INSERT or DELETE or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER chain_sweep_policies_console_notify AFTER INSERT OR DELETE OR UPDATE ON public.chain_sweep_policies FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_sweep_policies_console_notify ON public.chain_sweep_policies IS
    'Rule: an insert or a delete or an update of chain_sweep_policies reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or DELETE or UPDATE row trigger running notify_console_change. Without it: the console '
    'would show stale payouts, balances and cases until reloaded.';
