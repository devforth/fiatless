-- Rule: a network whose runtime identity or wallet root changes recounts its wallets' movements.
-- Mechanism: kept total, per row. It runs with JIT and sequential scans off (definitions/README.md, Planner
--   settings).
-- Without it: movements would stay spelled or matched by the network's old family.
CREATE OR REPLACE FUNCTION public.recount_movements_of_changed_network() RETURNS trigger
    LANGUAGE plpgsql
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
