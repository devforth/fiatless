-- Rule: a new Bitcoin sweep transaction link settles its transactions' landings.
-- Mechanism: kept total, per statement on bitcoin_sweep_transaction_links. It runs with JIT and sequential scans
--   off (definitions/README.md, Planner settings).
-- Without it: a linked consolidation would keep waiting in the landing queue.
CREATE OR REPLACE FUNCTION public.settle_landings_of_links() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    linked uuid[];
BEGIN
    SELECT array_agg(DISTINCT link.chain_transaction_id) INTO linked FROM inserted AS link;
    IF linked IS NOT NULL THEN
        PERFORM public.refresh_landings(linked);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.settle_landings_of_links() IS
    'Rule: a new Bitcoin sweep transaction link settles its transactions'' landings. Mechanism: kept total, per '
    'statement on bitcoin_sweep_transaction_links. It runs with JIT and sequential scans off '
    '(definitions/README.md, Planner settings). Without it: a linked consolidation would keep waiting in the '
    'landing queue.';

REVOKE ALL ON FUNCTION public.settle_landings_of_links() FROM PUBLIC;

-- Rule: a new Bitcoin sweep transaction link settles its transactions' landings.
-- Mechanism: kept total: AFTER INSERT statement trigger running settle_landings_of_links.
-- Without it: a linked consolidation would keep waiting in the landing queue.
CREATE OR REPLACE TRIGGER bitcoin_sweep_transaction_links_settle_landings AFTER INSERT ON public.bitcoin_sweep_transaction_links REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_links();
COMMENT ON TRIGGER bitcoin_sweep_transaction_links_settle_landings ON public.bitcoin_sweep_transaction_links IS
    'Rule: a new Bitcoin sweep transaction link settles its transactions'' landings. Mechanism: kept total: AFTER '
    'INSERT statement trigger running settle_landings_of_links. Without it: a linked consolidation would keep '
    'waiting in the landing queue.';
