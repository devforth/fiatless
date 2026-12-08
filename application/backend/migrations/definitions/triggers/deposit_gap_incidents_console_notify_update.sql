-- Rule: an update of deposit_gap_incidents reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF status, chain_balance, ledger_balance, delta, closed_at, credited_by,
--   credit_reason, credit_tx_hash row trigger, when ((OLD.status, OLD.chain_balance, OLD.ledger_balance, OLD.delta,
--   OLD.closed_at, OLD.credited_by, OLD.credit_reason, OLD.credit_tx_hash) IS DISTINCT FROM (NEW.status,
--   NEW.chain_balance, NEW.ledger_balance, NEW.delta, NEW.closed_at, NEW.credited_by, NEW.credit_reason,
--   NEW.credit_tx_hash)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER deposit_gap_incidents_console_notify_update
    AFTER UPDATE OF status, chain_balance, ledger_balance, delta, closed_at, credited_by, credit_reason, credit_tx_hash
    ON public.deposit_gap_incidents
    FOR EACH ROW
    WHEN ((OLD.status, OLD.chain_balance, OLD.ledger_balance, OLD.delta, OLD.closed_at, OLD.credited_by,
           OLD.credit_reason, OLD.credit_tx_hash)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_balance, NEW.ledger_balance, NEW.delta, NEW.closed_at, NEW.credited_by,
           NEW.credit_reason, NEW.credit_tx_hash))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER deposit_gap_incidents_console_notify_update ON public.deposit_gap_incidents IS
    'Rule: an update of deposit_gap_incidents reaches the console''s live view. Mechanism: console: AFTER UPDATE OF'
    ' status, chain_balance, ledger_balance, delta, closed_at, credited_by, credit_reason, credit_tx_hash row '
    'trigger, when ((OLD.status, OLD.chain_balance, OLD.ledger_balance, OLD.delta, OLD.closed_at, OLD.credited_by, '
    'OLD.credit_reason, OLD.credit_tx_hash) IS DISTINCT FROM (NEW.status, NEW.chain_balance, NEW.ledger_balance, '
    'NEW.delta, NEW.closed_at, NEW.credited_by, NEW.credit_reason, NEW.credit_tx_hash)), running '
    'notify_console_change. Without it: the console would show stale payouts, balances and cases until reloaded.';
