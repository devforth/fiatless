-- Rule: a chain transaction whose network or hash changes is queued again as a landing.
-- Mechanism: kept total, per row on chain_transactions. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a corrected transaction would be settled by its old hash.
CREATE OR REPLACE FUNCTION public.requeue_landings_of_changed_transaction() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM public.refresh_landings(ARRAY[NEW.id]);
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.requeue_landings_of_changed_transaction() IS
    'Rule: a chain transaction whose network or hash changes is queued again as a landing. Mechanism: kept total, '
    'per row on chain_transactions. It runs with JIT and sequential scans off (definitions/README.md, Planner '
    'settings). Without it: a corrected transaction would be settled by its old hash.';

REVOKE ALL ON FUNCTION public.requeue_landings_of_changed_transaction() FROM PUBLIC;

-- Rule: a chain transaction whose network or hash changes is queued again as a landing.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, tx_hash row trigger, when (((old.blockchain_id IS DISTINCT
--   FROM new.blockchain_id) OR (old.tx_hash IS DISTINCT FROM new.tx_hash))), running
--   requeue_landings_of_changed_transaction.
-- Without it: a corrected transaction would be settled by its old hash.
CREATE OR REPLACE TRIGGER chain_transactions_requeue_landings AFTER UPDATE OF blockchain_id, tx_hash ON public.chain_transactions FOR EACH ROW WHEN (((old.blockchain_id IS DISTINCT FROM new.blockchain_id) OR (old.tx_hash IS DISTINCT FROM new.tx_hash))) EXECUTE FUNCTION public.requeue_landings_of_changed_transaction();
COMMENT ON TRIGGER chain_transactions_requeue_landings ON public.chain_transactions IS
    'Rule: a chain transaction whose network or hash changes is queued again as a landing. Mechanism: kept total: '
    'AFTER UPDATE OF blockchain_id, tx_hash row trigger, when (((old.blockchain_id IS DISTINCT FROM '
    'new.blockchain_id) OR (old.tx_hash IS DISTINCT FROM new.tx_hash))), running '
    'requeue_landings_of_changed_transaction. Without it: a corrected transaction would be settled by its old hash.';
