-- Rule: a new Bitcoin sweep intent queues the transactions already landed with its txid.
-- Mechanism: kept total, per statement on bitcoin_sweep_intents. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a consolidation that landed before its intent was recorded would never be linked.
CREATE OR REPLACE FUNCTION public.queue_landings_of_bitcoin_sweep_intents() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    landings uuid[];
BEGIN
    SELECT array_agg(DISTINCT landed.id) INTO landings
      FROM inserted AS intent
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id FROM public.chain_transactions AS landed
            WHERE landed.tx_hash = intent.txid
           OFFSET 0) AS landed
     WHERE landed.blockchain_id = intent.blockchain_id;
    IF landings IS NOT NULL THEN
        PERFORM public.refresh_landings(landings);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.queue_landings_of_bitcoin_sweep_intents() IS
    'Rule: a new Bitcoin sweep intent queues the transactions already landed with its txid. Mechanism: kept total, '
    'per statement on bitcoin_sweep_intents. It runs with JIT and sequential scans off (definitions/README.md, '
    'Planner settings). Without it: a consolidation that landed before its intent was recorded would never be '
    'linked.';

REVOKE ALL ON FUNCTION public.queue_landings_of_bitcoin_sweep_intents() FROM PUBLIC;

-- Rule: a new Bitcoin sweep intent queues the transactions already landed with its txid.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_landings_of_bitcoin_sweep_intents.
-- Without it: a consolidation that landed before its intent was recorded would never be linked.
CREATE OR REPLACE TRIGGER bitcoin_sweep_intents_queue_landings AFTER INSERT ON public.bitcoin_sweep_intents REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_bitcoin_sweep_intents();
COMMENT ON TRIGGER bitcoin_sweep_intents_queue_landings ON public.bitcoin_sweep_intents IS
    'Rule: a new Bitcoin sweep intent queues the transactions already landed with its txid. Mechanism: kept total: '
    'AFTER INSERT statement trigger running queue_landings_of_bitcoin_sweep_intents. Without it: a consolidation '
    'that landed before its intent was recorded would never be linked.';
