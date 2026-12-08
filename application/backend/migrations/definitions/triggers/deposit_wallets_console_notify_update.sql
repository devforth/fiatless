-- Rule: an update of deposit_wallets reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, address, actual_address_type, history_sync_status,
--   history_sync_failure_code, history_sync_failure_message, history_sync_completed_at row trigger, when
--   ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR (old.address IS DISTINCT FROM new.address) OR
--   ((old.actual_address_type)::text IS DISTINCT FROM (new.actual_address_type)::text) OR
--   ((old.history_sync_status)::text IS DISTINCT FROM (new.history_sync_status)::text) OR
--   ((old.history_sync_failure_code)::text IS DISTINCT FROM (new.history_sync_failure_code)::text) OR
--   (old.history_sync_failure_message IS DISTINCT FROM new.history_sync_failure_message) OR
--   (old.history_sync_completed_at IS DISTINCT FROM new.history_sync_completed_at))), running
--   notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER deposit_wallets_console_notify_update AFTER UPDATE OF status, address, actual_address_type, history_sync_status, history_sync_failure_code, history_sync_failure_message, history_sync_completed_at ON public.deposit_wallets FOR EACH ROW WHEN ((((old.status)::text IS DISTINCT FROM (new.status)::text) OR (old.address IS DISTINCT FROM new.address) OR ((old.actual_address_type)::text IS DISTINCT FROM (new.actual_address_type)::text) OR ((old.history_sync_status)::text IS DISTINCT FROM (new.history_sync_status)::text) OR ((old.history_sync_failure_code)::text IS DISTINCT FROM (new.history_sync_failure_code)::text) OR (old.history_sync_failure_message IS DISTINCT FROM new.history_sync_failure_message) OR (old.history_sync_completed_at IS DISTINCT FROM new.history_sync_completed_at))) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER deposit_wallets_console_notify_update ON public.deposit_wallets IS
    'Rule: an update of deposit_wallets reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'status, address, actual_address_type, history_sync_status, history_sync_failure_code, '
    'history_sync_failure_message, history_sync_completed_at row trigger, when ((((old.status)::text IS DISTINCT '
    'FROM (new.status)::text) OR (old.address IS DISTINCT FROM new.address) OR ((old.actual_address_type)::text IS '
    'DISTINCT FROM (new.actual_address_type)::text) OR ((old.history_sync_status)::text IS DISTINCT FROM '
    '(new.history_sync_status)::text) OR ((old.history_sync_failure_code)::text IS DISTINCT FROM '
    '(new.history_sync_failure_code)::text) OR (old.history_sync_failure_message IS DISTINCT FROM '
    'new.history_sync_failure_message) OR (old.history_sync_completed_at IS DISTINCT FROM '
    'new.history_sync_completed_at))), running notify_console_change. Without it: the console would show stale '
    'payouts, balances and cases until reloaded.';
