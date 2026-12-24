-- Rule: wallet_movements follows each event whose status, finality or position changes.
-- Mechanism: kept total, per statement on chain_events. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a movement would show a reorged or unconfirmed transfer as final.
CREATE OR REPLACE FUNCTION public.recount_wallet_movements_of_changed_events() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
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
                           event.event_time, event.block_position, 1 AS sign
                      FROM new_events AS event
                    UNION ALL
                    SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status = 'orphaned',
                           event.event_time, event.block_position, -1
                      FROM old_events AS event) AS version
             GROUP BY version.id, version.blockchain_id, version.chain_transaction_id, version.orphaned,
                      version.event_time, version.block_position
            HAVING sum(version.sign) <> 0) AS changed
     WHERE changed.chain_transaction_id IS NOT NULL;
    IF touched IS NOT NULL THEN
        PERFORM public.recount_wallet_movements(touched);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_movements_of_changed_events() IS
    'Rule: wallet_movements follows each event whose status, finality or position changes. Mechanism: kept total, '
    'per statement on chain_events. It runs with JIT and sequential scans off (definitions/README.md, Planner '
    'settings). Without it: a movement would show a reorged or unconfirmed transfer as final.';

REVOKE ALL ON FUNCTION public.recount_wallet_movements_of_changed_events() FROM PUBLIC;

-- Rule: wallet_movements follows each event whose status, finality or position changes.
-- Mechanism: kept total: AFTER UPDATE statement trigger running recount_wallet_movements_of_changed_events.
-- Without it: a movement would show a reorged or unconfirmed transfer as final.
CREATE OR REPLACE TRIGGER chain_events_recount_wallet_movements AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_movements_of_changed_events();
COMMENT ON TRIGGER chain_events_recount_wallet_movements ON public.chain_events IS
    'Rule: wallet_movements follows each event whose status, finality or position changes. Mechanism: kept total: '
    'AFTER UPDATE statement trigger running recount_wallet_movements_of_changed_events. Without it: a movement '
    'would show a reorged or unconfirmed transfer as final.';
