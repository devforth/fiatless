-- Rule: an insert or an update of withdrawal_reservations reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER withdrawal_reservations_console_notify AFTER INSERT OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER withdrawal_reservations_console_notify ON public.withdrawal_reservations IS
    'Rule: an insert or an update of withdrawal_reservations reaches the console''s live view. Mechanism: console: '
    'AFTER INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show stale '
    'payouts, balances and cases until reloaded.';
