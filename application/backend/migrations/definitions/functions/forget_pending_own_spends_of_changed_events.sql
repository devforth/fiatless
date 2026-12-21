-- Rule: a transaction's kept own-spend verdicts go when one of its events is orphaned, restored or moved to another
--   transaction.
-- Mechanism: kept total, per statement on chain_events; a finality or position change keeps them. It runs with JIT
--   and sequential scans off (definitions/README.md, Planner settings).
-- Without it: a pending payment could be listed by a verdict a reorg made wrong.
CREATE OR REPLACE FUNCTION public.forget_pending_own_spends_of_changed_events() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    touched uuid[];
BEGIN
    SELECT array_agg(DISTINCT changed.chain_transaction_id) INTO touched
      FROM (SELECT version.chain_transaction_id
              FROM (SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status = 'orphaned' AS orphaned,
                           1 AS sign
                      FROM new_events AS event
                    UNION ALL
                    SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status = 'orphaned', -1
                      FROM old_events AS event) AS version
             GROUP BY version.id, version.blockchain_id, version.chain_transaction_id, version.orphaned
            HAVING sum(version.sign) <> 0) AS changed
     WHERE changed.chain_transaction_id IS NOT NULL;
    IF touched IS NOT NULL THEN
        PERFORM public.forget_pending_own_spends(touched);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.forget_pending_own_spends_of_changed_events() IS
    'Rule: a transaction''s kept own-spend verdicts go when one of its events is orphaned, restored or moved to '
    'another transaction. Mechanism: kept total, per statement on chain_events; a finality or position change keeps '
    'them. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a '
    'pending payment could be listed by a verdict a reorg made wrong.';

REVOKE ALL ON FUNCTION public.forget_pending_own_spends_of_changed_events() FROM PUBLIC;

-- Rule: a transaction's kept own-spend verdicts go when one of its events is orphaned, restored or moved to another
--   transaction.
-- Mechanism: kept total: AFTER UPDATE statement trigger running forget_pending_own_spends_of_changed_events.
-- Without it: a pending payment could be listed by a verdict a reorg made wrong.
CREATE OR REPLACE TRIGGER chain_events_forget_pending_own_spends AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events FOR EACH STATEMENT EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_events();
COMMENT ON TRIGGER chain_events_forget_pending_own_spends ON public.chain_events IS
    'Rule: a transaction''s kept own-spend verdicts go when one of its events is orphaned, restored or moved to '
    'another transaction. Mechanism: kept total: AFTER UPDATE statement trigger running '
    'forget_pending_own_spends_of_changed_events. Without it: a pending payment could be listed by a verdict a reorg '
    'made wrong.';
