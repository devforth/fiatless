-- Rule: an insert of ledger_postings reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER ledger_postings_console_notify AFTER INSERT ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER ledger_postings_console_notify ON public.ledger_postings IS
    'Rule: an insert of ledger_postings reaches the console''s live view. Mechanism: console: AFTER INSERT row '
    'trigger running notify_console_change. Without it: the console would show stale payouts, balances and cases '
    'until reloaded.';
