-- Rule: a network whose runtime identity or wallet root changes recounts its wallets' movements.
-- Mechanism: kept total, per row. It runs with JIT and sequential scans off (definitions/README.md, Planner
--   settings).
-- Without it: movements would stay spelled or matched by the network's old family.
CREATE OR REPLACE FUNCTION public.recount_movements_of_changed_network() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM public.recount_wallet_movements_of_wallets(ARRAY(
        SELECT ours.id
          FROM public.wallet_meta AS meta
          JOIN public.wallets AS ours ON ours.meta_id = meta.id
         WHERE meta.blockchain_id IN (
               SELECT changed.blockchain_id
                 FROM (SELECT CASE WHEN TG_OP <> 'INSERT' THEN OLD.blockchain_id END AS blockchain_id
                       UNION
                       SELECT CASE WHEN TG_OP <> 'DELETE' THEN NEW.blockchain_id END) AS changed)));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_movements_of_changed_network() IS
    'Rule: a network whose runtime identity or wallet root changes recounts its wallets'' movements. Mechanism: '
    'kept total, per row. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). '
    'Without it: movements would stay spelled or matched by the network''s old family.';

REVOKE ALL ON FUNCTION public.recount_movements_of_changed_network() FROM PUBLIC;

-- Rule: a network whose runtime identity or wallet root changes recounts its wallets' movements.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, namespace row trigger, when (((old.blockchain_id IS
--   DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))), running
--   recount_movements_of_changed_network.
-- Without it: movements would stay spelled or matched by the network's old family.
CREATE OR REPLACE TRIGGER chain_runtime_identities_recount_moved_wallet_movements AFTER UPDATE OF blockchain_id, namespace ON public.chain_runtime_identities FOR EACH ROW WHEN (((old.blockchain_id IS DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))) EXECUTE FUNCTION public.recount_movements_of_changed_network();
COMMENT ON TRIGGER chain_runtime_identities_recount_moved_wallet_movements ON public.chain_runtime_identities IS
    'Rule: a network whose runtime identity or wallet root changes recounts its wallets'' movements. Mechanism: '
    'kept total: AFTER UPDATE OF blockchain_id, namespace row trigger, when (((old.blockchain_id IS DISTINCT FROM '
    'new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))), running '
    'recount_movements_of_changed_network. Without it: movements would stay spelled or matched by the network''s '
    'old family.';

-- Rule: a network whose runtime identity or wallet root changes recounts its wallets' movements.
-- Mechanism: kept total: AFTER INSERT or DELETE row trigger running recount_movements_of_changed_network.
-- Without it: movements would stay spelled or matched by the network's old family.
CREATE OR REPLACE TRIGGER chain_runtime_identities_recount_wallet_movements AFTER INSERT OR DELETE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.recount_movements_of_changed_network();
COMMENT ON TRIGGER chain_runtime_identities_recount_wallet_movements ON public.chain_runtime_identities IS
    'Rule: a network whose runtime identity or wallet root changes recounts its wallets'' movements. Mechanism: '
    'kept total: AFTER INSERT or DELETE row trigger running recount_movements_of_changed_network. Without it: '
    'movements would stay spelled or matched by the network''s old family.';

-- Rule: a network whose runtime identity or wallet root changes recounts its wallets' movements.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id row trigger, when ((old.blockchain_id IS DISTINCT FROM
--   new.blockchain_id)), running recount_movements_of_changed_network.
-- Without it: movements would stay spelled or matched by the network's old family.
CREATE OR REPLACE TRIGGER wallet_meta_recount_wallet_movements AFTER UPDATE OF blockchain_id ON public.wallet_meta FOR EACH ROW WHEN ((old.blockchain_id IS DISTINCT FROM new.blockchain_id)) EXECUTE FUNCTION public.recount_movements_of_changed_network();
COMMENT ON TRIGGER wallet_meta_recount_wallet_movements ON public.wallet_meta IS
    'Rule: a network whose runtime identity or wallet root changes recounts its wallets'' movements. Mechanism: '
    'kept total: AFTER UPDATE OF blockchain_id row trigger, when ((old.blockchain_id IS DISTINCT FROM '
    'new.blockchain_id)), running recount_movements_of_changed_network. Without it: movements would stay spelled or'
    ' matched by the network''s old family.';
