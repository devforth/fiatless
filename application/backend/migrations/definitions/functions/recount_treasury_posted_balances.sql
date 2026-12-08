-- Rule: rebuilds one network's treasury_posted_balances from its postings.
-- Mechanism: kept total: the recount the triggers above call. It runs with JIT off (definitions/README.md, Planner
--   settings).
-- Without it: a network whose treasury moved would keep the old totals.
CREATE OR REPLACE FUNCTION public.recount_treasury_posted_balances(network uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    AS $$
BEGIN
    UPDATE public.treasury_posted_balances SET posted = 0 WHERE blockchain_id = network AND posted <> 0;
    INSERT INTO public.treasury_posted_balances AS balance (blockchain_id, chain_asset_id, posted)
    SELECT sums.blockchain_id, sums.chain_asset_id, sums.posted
      FROM public.treasury_posted_sums(network) AS sums
     ORDER BY 1, 2
    ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET posted = EXCLUDED.posted;
END;
$$;

COMMENT ON FUNCTION public.recount_treasury_posted_balances(network uuid) IS
    'Rule: rebuilds one network''s treasury_posted_balances from its postings. Mechanism: kept total: the recount '
    'the triggers above call. It runs with JIT off (definitions/README.md, Planner settings). Without it: a network'
    ' whose treasury moved would keep the old totals.';

REVOKE ALL ON FUNCTION public.recount_treasury_posted_balances(network uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.recount_treasury_posted_balances(network uuid) TO fiatless_runtime;
