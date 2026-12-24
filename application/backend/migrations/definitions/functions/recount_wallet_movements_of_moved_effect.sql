-- Rule: wallet_movements follows an effect whose address, amount or wallet changes.
-- Mechanism: kept total, per row on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a corrected effect would stay listed at its old wallet.
CREATE OR REPLACE FUNCTION public.recount_wallet_movements_of_moved_effect() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM public.recount_wallet_movements(ARRAY(
        SELECT event.chain_transaction_id FROM public.chain_events AS event
         WHERE event.id IN (OLD.event_id, NEW.event_id) AND event.chain_transaction_id IS NOT NULL));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_movements_of_moved_effect() IS
    'Rule: wallet_movements follows an effect whose address, amount or wallet changes. Mechanism: kept total, per '
    'row on chain_effects. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). '
    'Without it: a corrected effect would stay listed at its old wallet.';

REVOKE ALL ON FUNCTION public.recount_wallet_movements_of_moved_effect() FROM PUBLIC;

-- Rule: wallet_movements follows an effect whose address, amount or wallet changes.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind row
--   trigger, when ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind) IS
--   DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind)),
--   running recount_wallet_movements_of_moved_effect.
-- Without it: a corrected effect would stay listed at its old wallet.
CREATE OR REPLACE TRIGGER chain_effects_recount_moved_wallet_movement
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
