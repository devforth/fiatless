-- Rule: wallet_movements follows an effect whose address, amount or wallet changes.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind row
--   trigger, when ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind) IS
--   DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind)),
--   running recount_wallet_movements_of_moved_effect.
-- Without it: a corrected effect would stay listed at its old wallet.
CREATE TRIGGER chain_effects_recount_moved_wallet_movement
    AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind ON public.chain_effects
    FOR EACH ROW
    WHEN ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind)
          IS DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind))
    EXECUTE FUNCTION public.recount_wallet_movements_of_moved_effect();
COMMENT ON TRIGGER chain_effects_recount_moved_wallet_movement ON public.chain_effects IS
    'Rule: wallet_movements follows an effect whose address, amount or wallet changes. Mechanism: kept total: AFTER'
    ' UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind row trigger, when '
    '((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind) IS DISTINCT FROM '
    '(NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind)), running '
    'recount_wallet_movements_of_moved_effect. Without it: a corrected effect would stay listed at its old wallet.';
