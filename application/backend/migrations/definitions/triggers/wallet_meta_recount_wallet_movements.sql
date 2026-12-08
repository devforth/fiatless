-- Rule: a network whose runtime identity or wallet root changes recounts its wallets' movements.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id row trigger, when ((old.blockchain_id IS DISTINCT FROM
--   new.blockchain_id)), running recount_movements_of_changed_network.
-- Without it: movements would stay spelled or matched by the network's old family.
CREATE TRIGGER wallet_meta_recount_wallet_movements AFTER UPDATE OF blockchain_id ON public.wallet_meta FOR EACH ROW WHEN ((old.blockchain_id IS DISTINCT FROM new.blockchain_id)) EXECUTE FUNCTION public.recount_movements_of_changed_network();
COMMENT ON TRIGGER wallet_meta_recount_wallet_movements ON public.wallet_meta IS
    'Rule: a network whose runtime identity or wallet root changes recounts its wallets'' movements. Mechanism: '
    'kept total: AFTER UPDATE OF blockchain_id row trigger, when ((old.blockchain_id IS DISTINCT FROM '
    'new.blockchain_id)), running recount_movements_of_changed_network. Without it: movements would stay spelled or'
    ' matched by the network''s old family.';
