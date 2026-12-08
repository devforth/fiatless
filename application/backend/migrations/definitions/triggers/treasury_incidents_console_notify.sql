-- Rule: an insert or an update of treasury_incidents reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER treasury_incidents_console_notify AFTER INSERT OR UPDATE ON public.treasury_incidents FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_incidents_console_notify ON public.treasury_incidents IS
    'Rule: an insert or an update of treasury_incidents reaches the console''s live view. Mechanism: console: AFTER'
    ' INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show stale payouts,'
    ' balances and cases until reloaded.';
