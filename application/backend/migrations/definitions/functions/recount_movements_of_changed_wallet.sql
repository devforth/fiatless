-- Rule: a wallet whose address or root changes recounts its movements.
-- Mechanism: kept total, per row on wallets. It runs with JIT and sequential scans off (definitions/README.md,
--   Planner settings).
-- Without it: a wallet would keep the movements of its old address.
CREATE OR REPLACE FUNCTION public.recount_movements_of_changed_wallet() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.wallet_movements AS kept WHERE kept.wallet_id = OLD.id;
    PERFORM public.recount_wallet_movements_of_wallets(ARRAY[NEW.id]);
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_movements_of_changed_wallet() IS
    'Rule: a wallet whose address or root changes recounts its movements. Mechanism: kept total, per row on '
    'wallets. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a '
    'wallet would keep the movements of its old address.';

REVOKE ALL ON FUNCTION public.recount_movements_of_changed_wallet() FROM PUBLIC;

-- Rule: a wallet whose address or root changes recounts its movements.
-- Mechanism: kept total: AFTER UPDATE OF id, address, meta_id row trigger, when ((OLD.id, OLD.address, OLD.meta_id)
--   IS DISTINCT FROM (NEW.id, NEW.address, NEW.meta_id)), running recount_movements_of_changed_wallet.
-- Without it: a wallet would keep the movements of its old address.
CREATE OR REPLACE TRIGGER wallets_recount_moved_wallet_movements
    AFTER UPDATE OF id, address, meta_id ON public.wallets
    FOR EACH ROW WHEN ((OLD.id, OLD.address, OLD.meta_id) IS DISTINCT FROM (NEW.id, NEW.address, NEW.meta_id))
    EXECUTE FUNCTION public.recount_movements_of_changed_wallet();
COMMENT ON TRIGGER wallets_recount_moved_wallet_movements ON public.wallets IS
    'Rule: a wallet whose address or root changes recounts its movements. Mechanism: kept total: AFTER UPDATE OF '
    'id, address, meta_id row trigger, when ((OLD.id, OLD.address, OLD.meta_id) IS DISTINCT FROM (NEW.id, '
    'NEW.address, NEW.meta_id)), running recount_movements_of_changed_wallet. Without it: a wallet would keep the '
    'movements of its old address.';
