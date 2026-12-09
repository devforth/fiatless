-- Rule: a new chain transaction with the hash of an intent this system signed is queued as a landing.
-- Mechanism: kept total, per statement on chain_transactions. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a payout or sweep whose transaction landed would never be settled or linked.
CREATE OR REPLACE FUNCTION public.queue_landings_of_inserted_transactions() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    ours uuid[];
BEGIN
    SELECT array_agg(landed.id ORDER BY landed.id) INTO ours
      FROM inserted AS landed
     WHERE EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
        OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.txid = landed.tx_hash);
    IF ours IS NOT NULL THEN
        PERFORM public.refresh_landings(ours);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.queue_landings_of_inserted_transactions() IS
    'Rule: a new chain transaction with the hash of an intent this system signed is queued as a landing. Mechanism:'
    ' kept total, per statement on chain_transactions. It runs with JIT and sequential scans off '
    '(definitions/README.md, Planner settings). Without it: a payout or sweep whose transaction landed would never '
    'be settled or linked.';

REVOKE ALL ON FUNCTION public.queue_landings_of_inserted_transactions() FROM PUBLIC;

-- Rule: a new chain transaction with the hash of an intent this system signed is queued as a landing.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_landings_of_inserted_transactions.
-- Without it: a payout or sweep whose transaction landed would never be settled or linked.
CREATE OR REPLACE TRIGGER chain_transactions_queue_landings AFTER INSERT ON public.chain_transactions REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_inserted_transactions();
COMMENT ON TRIGGER chain_transactions_queue_landings ON public.chain_transactions IS
    'Rule: a new chain transaction with the hash of an intent this system signed is queued as a landing. Mechanism:'
    ' kept total: AFTER INSERT statement trigger running queue_landings_of_inserted_transactions. Without it: a '
    'payout or sweep whose transaction landed would never be settled or linked.';
