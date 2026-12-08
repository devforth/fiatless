-- Rule: an insert of chain_sync_checkpoints reaches the console's live view.
-- Mechanism: console: AFTER INSERT row trigger running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER chain_sync_checkpoints_console_notify AFTER INSERT ON public.chain_sync_checkpoints FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_sync_checkpoints_console_notify ON public.chain_sync_checkpoints IS
    'Rule: an insert of chain_sync_checkpoints reaches the console''s live view. Mechanism: console: AFTER INSERT '
    'row trigger running notify_console_change. Without it: the console would show stale payouts, balances and '
    'cases until reloaded.';
