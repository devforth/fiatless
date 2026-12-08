-- Rule: an update of withdrawals reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, chain_transaction_id, tx_hash, attempt_count, max_attempts,
--   next_attempt_at, last_attempt_at, last_error, failure_code, failure_message, broadcast_at, completed_at row
--   trigger, when (NEW.kind = 'payout' AND (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count,
--   OLD.max_attempts, OLD.next_attempt_at, OLD.last_attempt_at, OLD.last_error, OLD.failure_code,
--   OLD.failure_message, OLD.broadcast_at, OLD.completed_at) IS DISTINCT FROM (NEW.status,
--   NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, NEW.max_attempts, NEW.next_attempt_at,
--   NEW.last_attempt_at, NEW.last_error, NEW.failure_code, NEW.failure_message, NEW.broadcast_at,
--   NEW.completed_at)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER withdrawals_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, attempt_count, max_attempts,
                    next_attempt_at, last_attempt_at, last_error, failure_code, failure_message,
                    broadcast_at, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind = 'payout' AND
          (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count, OLD.max_attempts,
           OLD.next_attempt_at, OLD.last_attempt_at, OLD.last_error, OLD.failure_code,
           OLD.failure_message, OLD.broadcast_at, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, NEW.max_attempts,
           NEW.next_attempt_at, NEW.last_attempt_at, NEW.last_error, NEW.failure_code,
           NEW.failure_message, NEW.broadcast_at, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER withdrawals_console_notify_update ON public.withdrawals IS
    'Rule: an update of withdrawals reaches the console''s live view. Mechanism: console: AFTER UPDATE OF status, '
    'chain_transaction_id, tx_hash, attempt_count, max_attempts, next_attempt_at, last_attempt_at, last_error, '
    'failure_code, failure_message, broadcast_at, completed_at row trigger, when (NEW.kind = ''payout'' AND '
    '(OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count, OLD.max_attempts, OLD.next_attempt_at, '
    'OLD.last_attempt_at, OLD.last_error, OLD.failure_code, OLD.failure_message, OLD.broadcast_at, '
    'OLD.completed_at) IS DISTINCT FROM (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, '
    'NEW.max_attempts, NEW.next_attempt_at, NEW.last_attempt_at, NEW.last_error, NEW.failure_code, '
    'NEW.failure_message, NEW.broadcast_at, NEW.completed_at)), running notify_console_change. Without it: the '
    'console would show stale payouts, balances and cases until reloaded.';
