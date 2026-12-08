-- Rule: an update of withdrawals reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, chain_transaction_id, tx_hash, last_error, failure_code, completed_at
--   row trigger, when (NEW.kind <> 'payout' AND (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.last_error,
--   OLD.failure_code, OLD.completed_at) IS DISTINCT FROM (NEW.status, NEW.chain_transaction_id, NEW.tx_hash,
--   NEW.last_error, NEW.failure_code, NEW.completed_at)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER withdrawals_internal_move_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, last_error, failure_code, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind <> 'payout' AND
          (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.last_error, OLD.failure_code, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.last_error, NEW.failure_code, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change('internal_moves');
COMMENT ON TRIGGER withdrawals_internal_move_console_notify_update ON public.withdrawals IS
    'Rule: an update of withdrawals reaches the console''s live view. Mechanism: console: AFTER UPDATE OF status, '
    'chain_transaction_id, tx_hash, last_error, failure_code, completed_at row trigger, when (NEW.kind <> '
    '''payout'' AND (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.last_error, OLD.failure_code, '
    'OLD.completed_at) IS DISTINCT FROM (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.last_error, '
    'NEW.failure_code, NEW.completed_at)), running notify_console_change. Without it: the console would show stale '
    'payouts, balances and cases until reloaded.';
