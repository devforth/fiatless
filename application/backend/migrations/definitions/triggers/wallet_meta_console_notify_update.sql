-- Rule: an update of wallet_meta reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF history_sync_status, history_sync_failure_code, history_sync_failure_message,
--   history_sync_completed_at row trigger, when ((OLD.history_sync_status, OLD.history_sync_failure_code,
--   OLD.history_sync_failure_message, OLD.history_sync_completed_at) IS DISTINCT FROM (NEW.history_sync_status,
--   NEW.history_sync_failure_code, NEW.history_sync_failure_message, NEW.history_sync_completed_at)), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER wallet_meta_console_notify_update
    AFTER UPDATE OF history_sync_status, history_sync_failure_code, history_sync_failure_message,
                    history_sync_completed_at
    ON public.wallet_meta
    FOR EACH ROW
    WHEN ((OLD.history_sync_status, OLD.history_sync_failure_code, OLD.history_sync_failure_message,
           OLD.history_sync_completed_at)
          IS DISTINCT FROM
          (NEW.history_sync_status, NEW.history_sync_failure_code, NEW.history_sync_failure_message,
           NEW.history_sync_completed_at))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER wallet_meta_console_notify_update ON public.wallet_meta IS
    'Rule: an update of wallet_meta reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'history_sync_status, history_sync_failure_code, history_sync_failure_message, history_sync_completed_at row '
    'trigger, when ((OLD.history_sync_status, OLD.history_sync_failure_code, OLD.history_sync_failure_message, '
    'OLD.history_sync_completed_at) IS DISTINCT FROM (NEW.history_sync_status, NEW.history_sync_failure_code, '
    'NEW.history_sync_failure_message, NEW.history_sync_completed_at)), running notify_console_change. Without it: '
    'the console would show stale payouts, balances and cases until reloaded.';
