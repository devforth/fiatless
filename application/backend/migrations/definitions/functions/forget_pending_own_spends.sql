-- Rule: drops the kept own-spend verdicts of the given transactions.
-- Mechanism: kept total: the forget the verdict triggers call; it locks each transaction's row by key first, so a
--   batch judging one commits its row before this drops it. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a pending payment could be listed by a verdict judged before the change that made it wrong.
CREATE OR REPLACE FUNCTION public.forget_pending_own_spends(transaction_ids uuid[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    -- By key from the array: tested beside the state, the lock walked every pending transaction of the install.
    PERFORM 1
       FROM (SELECT DISTINCT wanted.id FROM unnest(transaction_ids) AS wanted (id) ORDER BY 1) AS wanted
      CROSS JOIN LATERAL (
            SELECT payment.id FROM public.chain_transactions AS payment WHERE payment.id = wanted.id
            FOR NO KEY UPDATE) AS payment;
    DELETE FROM public.pending_own_spend_verdicts AS kept WHERE kept.chain_transaction_id = ANY (transaction_ids);
END;
$$;

COMMENT ON FUNCTION public.forget_pending_own_spends(transaction_ids uuid[]) IS
    'Rule: drops the kept own-spend verdicts of the given transactions. Mechanism: kept total: the forget the '
    'verdict triggers call; it locks each transaction''s row by key first, so a batch judging one commits its row '
    'before this drops it. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). '
    'Without it: a pending payment could be listed by a verdict judged before the change that made it wrong.';

REVOKE ALL ON FUNCTION public.forget_pending_own_spends(transaction_ids uuid[]) FROM PUBLIC;
GRANT ALL ON FUNCTION public.forget_pending_own_spends(transaction_ids uuid[]) TO fiatless_runtime;
