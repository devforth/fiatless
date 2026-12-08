-- Rule: an update of xrpl_account_reserves reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops
--   row trigger, when ((OLD.xrp_balance_drops, OLD.owner_count, OLD.reserve_base_drops,
--   OLD.reserve_increment_drops) IS DISTINCT FROM (NEW.xrp_balance_drops, NEW.owner_count, NEW.reserve_base_drops,
--   NEW.reserve_increment_drops)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER xrpl_account_reserves_console_notify_update
    AFTER UPDATE OF xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops
    ON public.xrpl_account_reserves
    FOR EACH ROW
    WHEN ((OLD.xrp_balance_drops, OLD.owner_count, OLD.reserve_base_drops, OLD.reserve_increment_drops)
          IS DISTINCT FROM
          (NEW.xrp_balance_drops, NEW.owner_count, NEW.reserve_base_drops, NEW.reserve_increment_drops))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER xrpl_account_reserves_console_notify_update ON public.xrpl_account_reserves IS
    'Rule: an update of xrpl_account_reserves reaches the console''s live view. Mechanism: console: AFTER UPDATE OF'
    ' xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops row trigger, when '
    '((OLD.xrp_balance_drops, OLD.owner_count, OLD.reserve_base_drops, OLD.reserve_increment_drops) IS DISTINCT '
    'FROM (NEW.xrp_balance_drops, NEW.owner_count, NEW.reserve_base_drops, NEW.reserve_increment_drops)), running '
    'notify_console_change. Without it: the console would show stale payouts, balances and cases until reloaded.';
