-- Rule: an insert of market_rate_provider_polls reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER market_rate_provider_polls_console_notify AFTER INSERT ON public.market_rate_provider_polls FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER market_rate_provider_polls_console_notify ON public.market_rate_provider_polls IS
    'Rule: an insert of market_rate_provider_polls reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT row trigger running notify_console_change. Without it: the console would show stale payouts, balances '
    'and cases until reloaded.';
