-- Rule: an insert of audit_events reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER audit_events_console_notify AFTER INSERT ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER audit_events_console_notify ON public.audit_events IS
    'Rule: an insert of audit_events reaches the console''s live view. Mechanism: console: AFTER INSERT row trigger'
    ' running notify_console_change. Without it: the console would show stale payouts, balances and cases until '
    'reloaded.';
