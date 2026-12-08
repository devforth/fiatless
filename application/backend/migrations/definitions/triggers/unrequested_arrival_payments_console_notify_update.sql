-- Rule: an update of unrequested_arrival_payments reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF amount row trigger, when ((old.amount IS DISTINCT FROM new.amount)), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER unrequested_arrival_payments_console_notify_update AFTER UPDATE OF amount ON public.unrequested_arrival_payments FOR EACH ROW WHEN ((old.amount IS DISTINCT FROM new.amount)) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER unrequested_arrival_payments_console_notify_update ON public.unrequested_arrival_payments IS
    'Rule: an update of unrequested_arrival_payments reaches the console''s live view. Mechanism: console: AFTER '
    'UPDATE OF amount row trigger, when ((old.amount IS DISTINCT FROM new.amount)), running notify_console_change. '
    'Without it: the console would show stale payouts, balances and cases until reloaded.';
