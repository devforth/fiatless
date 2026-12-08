-- Rule: a network whose runtime identity or wallet root changes recounts its wallets' movements.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, namespace row trigger, when (((old.blockchain_id IS
--   DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))), running
--   recount_movements_of_changed_network.
-- Without it: movements would stay spelled or matched by the network's old family.
CREATE TRIGGER chain_runtime_identities_recount_moved_wallet_movements AFTER UPDATE OF blockchain_id, namespace ON public.chain_runtime_identities FOR EACH ROW WHEN (((old.blockchain_id IS DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))) EXECUTE FUNCTION public.recount_movements_of_changed_network();
COMMENT ON TRIGGER chain_runtime_identities_recount_moved_wallet_movements ON public.chain_runtime_identities IS
    'Rule: a network whose runtime identity or wallet root changes recounts its wallets'' movements. Mechanism: '
    'kept total: AFTER UPDATE OF blockchain_id, namespace row trigger, when (((old.blockchain_id IS DISTINCT FROM '
    'new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))), running '
    'recount_movements_of_changed_network. Without it: movements would stay spelled or matched by the network''s '
    'old family.';
