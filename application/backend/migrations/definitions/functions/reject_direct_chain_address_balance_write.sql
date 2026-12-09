-- Rule: chain_address_balances is written only by the effects and events it sums.
-- Mechanism: reject, unless the write comes from its kept-total triggers. It runs with JIT off
--   (definitions/README.md, Planner settings).
-- Without it: a hand edit could make an address's confirmed balance disagree with the chain.
CREATE OR REPLACE FUNCTION public.reject_direct_chain_address_balance_write() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' OR pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION 'a chain address balance is written only by the effects and events it sums'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.reject_direct_chain_address_balance_write() IS
    'Rule: chain_address_balances is written only by the effects and events it sums. Mechanism: reject, unless the '
    'write comes from its kept-total triggers. It runs with JIT off (definitions/README.md, Planner settings). '
    'Without it: a hand edit could make an address''s confirmed balance disagree with the chain.';

REVOKE ALL ON FUNCTION public.reject_direct_chain_address_balance_write() FROM PUBLIC;

-- Rule: chain_address_balances is written only by the effects and events it sums.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running
--   reject_direct_chain_address_balance_write.
-- Without it: a hand edit could make an address's confirmed balance disagree with the chain.
CREATE OR REPLACE TRIGGER chain_address_balances_follow_effects BEFORE INSERT OR DELETE OR UPDATE ON public.chain_address_balances FOR EACH ROW EXECUTE FUNCTION public.reject_direct_chain_address_balance_write();
COMMENT ON TRIGGER chain_address_balances_follow_effects ON public.chain_address_balances IS
    'Rule: chain_address_balances is written only by the effects and events it sums. Mechanism: reject: BEFORE '
    'INSERT or DELETE or UPDATE row trigger running reject_direct_chain_address_balance_write. Without it: a hand '
    'edit could make an address''s confirmed balance disagree with the chain.';
