-- Rule: an insert or a delete of unrequested_arrival_payments reaches the console's live view.
-- Mechanism: console: AFTER INSERT or DELETE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER unrequested_arrival_payments_console_notify AFTER INSERT OR DELETE ON public.unrequested_arrival_payments FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER unrequested_arrival_payments_console_notify ON public.unrequested_arrival_payments IS
    'Rule: an insert or a delete of unrequested_arrival_payments reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or DELETE row trigger running notify_console_change. Without it: the console would show '
    'stale payouts, balances and cases until reloaded.';
