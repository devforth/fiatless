-- Rule: a network whose runtime identity or wallet root changes recounts its wallets' movements.
-- Mechanism: kept total: AFTER INSERT or DELETE row trigger running recount_movements_of_changed_network.
-- Without it: movements would stay spelled or matched by the network's old family.
CREATE TRIGGER chain_runtime_identities_recount_wallet_movements AFTER INSERT OR DELETE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.recount_movements_of_changed_network();
COMMENT ON TRIGGER chain_runtime_identities_recount_wallet_movements ON public.chain_runtime_identities IS
    'Rule: a network whose runtime identity or wallet root changes recounts its wallets'' movements. Mechanism: '
    'kept total: AFTER INSERT or DELETE row trigger running recount_movements_of_changed_network. Without it: '
    'movements would stay spelled or matched by the network''s old family.';
