-- Rule: a new payout intent queues the transactions already landed with its hash.
-- Mechanism: kept total, per statement on signed_transaction_intents. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a payout whose transaction landed before its intent was recorded would never be settled.
CREATE OR REPLACE FUNCTION public.queue_landings_of_payout_intents() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    landings uuid[];
BEGIN
    SELECT array_agg(landed.id ORDER BY landed.id) INTO landings
      FROM inserted AS intent
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id FROM public.chain_transactions AS landed
            WHERE landed.tx_hash = intent.tx_hash
           OFFSET 0) AS landed
     WHERE landed.blockchain_id = intent.blockchain_id;
    IF landings IS NOT NULL THEN
        PERFORM public.refresh_landings(landings);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.queue_landings_of_payout_intents() IS
    'Rule: a new payout intent queues the transactions already landed with its hash. Mechanism: kept total, per '
    'statement on signed_transaction_intents. It runs with JIT and sequential scans off (definitions/README.md, '
    'Planner settings). Without it: a payout whose transaction landed before its intent was recorded would never be'
    ' settled.';

REVOKE ALL ON FUNCTION public.queue_landings_of_payout_intents() FROM PUBLIC;

-- Rule: a new payout intent queues the transactions already landed with its hash.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_landings_of_payout_intents.
-- Without it: a payout whose transaction landed before its intent was recorded would never be settled.
CREATE OR REPLACE TRIGGER signed_transaction_intents_queue_landings AFTER INSERT ON public.signed_transaction_intents REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_payout_intents();
COMMENT ON TRIGGER signed_transaction_intents_queue_landings ON public.signed_transaction_intents IS
    'Rule: a new payout intent queues the transactions already landed with its hash. Mechanism: kept total: AFTER '
    'INSERT statement trigger running queue_landings_of_payout_intents. Without it: a payout whose transaction '
    'landed before its intent was recorded would never be settled.';
