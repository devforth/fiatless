-- Rule: the landing queues drop deleted transactions.
-- Mechanism: kept total, per statement on chain_transactions. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: the settle and link passes would chase transactions that no longer exist.
CREATE OR REPLACE FUNCTION public.forget_landings_of_deleted_transactions() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.unsettled_payout_landings AS waiting
     WHERE waiting.chain_transaction_id = ANY (ARRAY(SELECT deleted.id FROM deleted));
    DELETE FROM public.unlinked_sweep_landings AS waiting
     WHERE waiting.chain_transaction_id = ANY (ARRAY(SELECT deleted.id FROM deleted));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.forget_landings_of_deleted_transactions() IS
    'Rule: the landing queues drop deleted transactions. Mechanism: kept total, per statement on '
    'chain_transactions. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). '
    'Without it: the settle and link passes would chase transactions that no longer exist.';

REVOKE ALL ON FUNCTION public.forget_landings_of_deleted_transactions() FROM PUBLIC;
