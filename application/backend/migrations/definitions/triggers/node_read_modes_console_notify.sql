-- Rule: an insert or a delete or an update of node_read_modes reaches the console's live view.
-- Mechanism: console: AFTER INSERT or DELETE or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER node_read_modes_console_notify AFTER INSERT OR DELETE OR UPDATE ON public.node_read_modes FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER node_read_modes_console_notify ON public.node_read_modes IS
    'Rule: an insert or a delete or an update of node_read_modes reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or DELETE or UPDATE row trigger running notify_console_change. Without it: the console '
    'would show stale payouts, balances and cases until reloaded.';
