-- Rule: chain_address_balances drops what a deleted effect had counted.
-- Mechanism: kept total: AFTER DELETE statement trigger running count_deleted_chain_address_balances.
-- Without it: a deleted effect would stay in an address's confirmed balance.
CREATE TRIGGER chain_effects_uncount_address_balances AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.count_deleted_chain_address_balances();
COMMENT ON TRIGGER chain_effects_uncount_address_balances ON public.chain_effects IS
    'Rule: chain_address_balances drops what a deleted effect had counted. Mechanism: kept total: AFTER DELETE '
    'statement trigger running count_deleted_chain_address_balances. Without it: a deleted effect would stay in an '
    'address''s confirmed balance.';
