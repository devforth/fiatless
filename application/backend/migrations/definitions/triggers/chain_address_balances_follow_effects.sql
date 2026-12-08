-- Rule: chain_address_balances is written only by the effects and events it sums.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running
--   reject_direct_chain_address_balance_write.
-- Without it: a hand edit could make an address's confirmed balance disagree with the chain.
CREATE TRIGGER chain_address_balances_follow_effects BEFORE INSERT OR DELETE OR UPDATE ON public.chain_address_balances FOR EACH ROW EXECUTE FUNCTION public.reject_direct_chain_address_balance_write();
COMMENT ON TRIGGER chain_address_balances_follow_effects ON public.chain_address_balances IS
    'Rule: chain_address_balances is written only by the effects and events it sums. Mechanism: reject: BEFORE '
    'INSERT or DELETE or UPDATE row trigger running reject_direct_chain_address_balance_write. Without it: a hand '
    'edit could make an address''s confirmed balance disagree with the chain.';
