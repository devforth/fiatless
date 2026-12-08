-- Rule: chain_address_balances counts each new effect of a canonical, confirmed event.
-- Mechanism: kept total: AFTER INSERT statement trigger running count_inserted_chain_address_balances.
-- Without it: an address's confirmed balance would miss effects written to an already confirmed event.
CREATE TRIGGER chain_effects_count_address_balances AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.count_inserted_chain_address_balances();
COMMENT ON TRIGGER chain_effects_count_address_balances ON public.chain_effects IS
    'Rule: chain_address_balances counts each new effect of a canonical, confirmed event. Mechanism: kept total: '
    'AFTER INSERT statement trigger running count_inserted_chain_address_balances. Without it: an address''s '
    'confirmed balance would miss effects written to an already confirmed event.';
