-- Rule: an insert of outbound_reconciliation_cases reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER outbound_reconciliation_cases_console_notify AFTER INSERT ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER outbound_reconciliation_cases_console_notify ON public.outbound_reconciliation_cases IS
    'Rule: an insert of outbound_reconciliation_cases reaches the console''s live view. Mechanism: console: AFTER '
    'INSERT row trigger running notify_console_change. Without it: the console would show stale payouts, balances '
    'and cases until reloaded.';
