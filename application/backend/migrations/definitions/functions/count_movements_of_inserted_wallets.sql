-- Rule: a new wallet's movement list starts with the effects already at its address.
-- Mechanism: kept total, per statement on wallets. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a wallet created after money reached its address would show none of it.
CREATE OR REPLACE FUNCTION public.count_movements_of_inserted_wallets() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM public.recount_wallet_movements_of_wallets(ARRAY(SELECT inserted.id FROM inserted));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.count_movements_of_inserted_wallets() IS
    'Rule: a new wallet''s movement list starts with the effects already at its address. Mechanism: kept total, per'
    ' statement on wallets. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). '
    'Without it: a wallet created after money reached its address would show none of it.';

REVOKE ALL ON FUNCTION public.count_movements_of_inserted_wallets() FROM PUBLIC;

-- Rule: a new wallet's movement list starts with the effects already at its address.
-- Mechanism: kept total: AFTER INSERT statement trigger running count_movements_of_inserted_wallets.
-- Without it: a wallet created after money reached its address would show none of it.
CREATE OR REPLACE TRIGGER wallets_count_wallet_movements AFTER INSERT ON public.wallets REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.count_movements_of_inserted_wallets();
COMMENT ON TRIGGER wallets_count_wallet_movements ON public.wallets IS
    'Rule: a new wallet''s movement list starts with the effects already at its address. Mechanism: kept total: '
    'AFTER INSERT statement trigger running count_movements_of_inserted_wallets. Without it: a wallet created after'
    ' money reached its address would show none of it.';
