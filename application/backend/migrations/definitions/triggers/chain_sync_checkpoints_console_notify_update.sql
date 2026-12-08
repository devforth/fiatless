-- Rule: an update of chain_sync_checkpoints reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF next_position, observed_position, safe_position, finalized_position,
--   node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag, halted_at, halt_reason, last_error
--   row trigger, when ((OLD.next_position, OLD.observed_position, OLD.safe_position, OLD.finalized_position,
--   OLD.node_heads_observed_at, OLD.last_successful_scan_at, OLD.scanner_stale, OLD.scanner_lag, OLD.halted_at,
--   OLD.halt_reason, OLD.last_error) IS DISTINCT FROM (NEW.next_position, NEW.observed_position, NEW.safe_position,
--   NEW.finalized_position, NEW.node_heads_observed_at, NEW.last_successful_scan_at, NEW.scanner_stale,
--   NEW.scanner_lag, NEW.halted_at, NEW.halt_reason, NEW.last_error)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER chain_sync_checkpoints_console_notify_update
    AFTER UPDATE OF next_position, observed_position, safe_position, finalized_position,
                    node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag,
                    halted_at, halt_reason, last_error
    ON public.chain_sync_checkpoints
    FOR EACH ROW
    WHEN ((OLD.next_position, OLD.observed_position, OLD.safe_position, OLD.finalized_position,
           OLD.node_heads_observed_at, OLD.last_successful_scan_at, OLD.scanner_stale,
           OLD.scanner_lag, OLD.halted_at, OLD.halt_reason, OLD.last_error)
          IS DISTINCT FROM
          (NEW.next_position, NEW.observed_position, NEW.safe_position, NEW.finalized_position,
           NEW.node_heads_observed_at, NEW.last_successful_scan_at, NEW.scanner_stale,
           NEW.scanner_lag, NEW.halted_at, NEW.halt_reason, NEW.last_error))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_sync_checkpoints_console_notify_update ON public.chain_sync_checkpoints IS
    'Rule: an update of chain_sync_checkpoints reaches the console''s live view. Mechanism: console: AFTER UPDATE '
    'OF next_position, observed_position, safe_position, finalized_position, node_heads_observed_at, '
    'last_successful_scan_at, scanner_stale, scanner_lag, halted_at, halt_reason, last_error row trigger, when '
    '((OLD.next_position, OLD.observed_position, OLD.safe_position, OLD.finalized_position, '
    'OLD.node_heads_observed_at, OLD.last_successful_scan_at, OLD.scanner_stale, OLD.scanner_lag, OLD.halted_at, '
    'OLD.halt_reason, OLD.last_error) IS DISTINCT FROM (NEW.next_position, NEW.observed_position, '
    'NEW.safe_position, NEW.finalized_position, NEW.node_heads_observed_at, NEW.last_successful_scan_at, '
    'NEW.scanner_stale, NEW.scanner_lag, NEW.halted_at, NEW.halt_reason, NEW.last_error)), running '
    'notify_console_change. Without it: the console would show stale payouts, balances and cases until reloaded.';
