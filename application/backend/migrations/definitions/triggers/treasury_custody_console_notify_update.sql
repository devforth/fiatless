-- Rule: an update of treasury_custody reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF position, block_hash, source, treasury_balance, unsettled_reason,
--   treasury_counted row trigger, when ((OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance,
--   OLD.unsettled_reason, OLD.treasury_counted) IS DISTINCT FROM (NEW.position, NEW.block_hash, NEW.source,
--   NEW.treasury_balance, NEW.unsettled_reason, NEW.treasury_counted)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER treasury_custody_console_notify_update
    AFTER UPDATE OF position, block_hash, source, treasury_balance, unsettled_reason, treasury_counted
    ON public.treasury_custody
    FOR EACH ROW
    WHEN ((OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance, OLD.unsettled_reason,
           OLD.treasury_counted)
          IS DISTINCT FROM
          (NEW.position, NEW.block_hash, NEW.source, NEW.treasury_balance, NEW.unsettled_reason,
           NEW.treasury_counted))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER treasury_custody_console_notify_update ON public.treasury_custody IS
    'Rule: an update of treasury_custody reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'position, block_hash, source, treasury_balance, unsettled_reason, treasury_counted row trigger, when '
    '((OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance, OLD.unsettled_reason, OLD.treasury_counted) '
    'IS DISTINCT FROM (NEW.position, NEW.block_hash, NEW.source, NEW.treasury_balance, NEW.unsettled_reason, '
    'NEW.treasury_counted)), running notify_console_change. Without it: the console would show stale payouts, '
    'balances and cases until reloaded.';
