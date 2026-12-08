-- Rule: an effect whose address, asset, amount or network changes moves its count in chain_address_balances, and
--   the treasury's posted totals follow when it was posted.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind row
--   trigger, when ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind) IS
--   DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind)),
--   running count_moved_chain_address_balance.
-- Without it: a corrected effect would be counted at its old address or amount.
CREATE TRIGGER chain_effects_move_address_balance
    AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind ON public.chain_effects
    FOR EACH ROW
    WHEN ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind)
          IS DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind))
    EXECUTE FUNCTION public.count_moved_chain_address_balance();
COMMENT ON TRIGGER chain_effects_move_address_balance ON public.chain_effects IS
    'Rule: an effect whose address, asset, amount or network changes moves its count in chain_address_balances, and'
    ' the treasury''s posted totals follow when it was posted. Mechanism: kept total: AFTER UPDATE OF '
    'blockchain_id, event_id, chain_asset_id, address, amount, kind row trigger, when ((OLD.blockchain_id, '
    'OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind) IS DISTINCT FROM (NEW.blockchain_id, '
    'NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind)), running '
    'count_moved_chain_address_balance. Without it: a corrected effect would be counted at its old address or '
    'amount.';
