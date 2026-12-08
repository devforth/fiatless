-- Rule: an insert or an update of outbound_canonical_reorg_cases reaches the console's live view.
-- Mechanism: console: AFTER INSERT or UPDATE row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER outbound_canonical_reorg_cases_console_notify AFTER INSERT OR UPDATE ON public.outbound_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER outbound_canonical_reorg_cases_console_notify ON public.outbound_canonical_reorg_cases IS
    'Rule: an insert or an update of outbound_canonical_reorg_cases reaches the console''s live view. Mechanism: '
    'console: AFTER INSERT or UPDATE row trigger running notify_console_change. Without it: the console would show '
    'stale payouts, balances and cases until reloaded.';
