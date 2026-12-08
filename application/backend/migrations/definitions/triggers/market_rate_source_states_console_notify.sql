-- Rule: an insert or an update of market_rate_source_states reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER market_rate_source_states_console_notify AFTER INSERT OR UPDATE ON public.market_rate_source_states FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER market_rate_source_states_console_notify ON public.market_rate_source_states IS
    'Rule: an insert or an update of market_rate_source_states reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show '
    'stale payouts, balances and cases until reloaded.';
