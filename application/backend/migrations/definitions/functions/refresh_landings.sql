-- Rule: rebuilds the landing queues of the given transactions: a payout intent's landing waits to settle, a Bitcoin
--   sweep intent's waits to be linked.
-- Mechanism: kept total: the refresh the landing triggers call. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a landed payout or sweep would never be settled or linked.
CREATE OR REPLACE FUNCTION public.refresh_landings(transaction_ids uuid[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.unsettled_payout_landings AS waiting WHERE waiting.chain_transaction_id = ANY (transaction_ids);
    INSERT INTO public.unsettled_payout_landings (signed_transaction_intent_id, withdrawal_id, blockchain_id,
                                                  chain_transaction_id)
    SELECT intent.id, intent.withdrawal_id, landed.blockchain_id, landed.id
      FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id, landed.tx_hash
             FROM public.chain_transactions AS landed WHERE landed.id = touched.id
           OFFSET 0) AS landed
     -- By hash alone (idx_signed_transaction_intents_tx_hash), then the network: on statistics of a young table a probe by both keys
     -- was priced through the (network, signed bytes) index and read the network's every intent.
     CROSS JOIN LATERAL (
           SELECT intent.id, intent.withdrawal_id, intent.blockchain_id
             FROM public.signed_transaction_intents AS intent
            WHERE intent.tx_hash = landed.tx_hash
           OFFSET 0) AS intent
     CROSS JOIN LATERAL (
           SELECT signed.kind FROM public.withdrawals AS signed WHERE signed.id = intent.withdrawal_id
           OFFSET 0) AS signed
     WHERE intent.blockchain_id = landed.blockchain_id AND signed.kind = 'payout' AND NOT EXISTS (
           SELECT 1 FROM public.ledger_postings AS settled
            WHERE settled.withdrawal_id = intent.withdrawal_id AND settled.source_type = 'withdrawal_settlement')
     ORDER BY 1
    ON CONFLICT (signed_transaction_intent_id) DO NOTHING;
    DELETE FROM public.unlinked_sweep_landings AS waiting WHERE waiting.chain_transaction_id = ANY (transaction_ids);
    INSERT INTO public.unlinked_sweep_landings (chain_transaction_id, blockchain_id)
    SELECT landed.id, landed.blockchain_id
      FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id, landed.tx_hash
             FROM public.chain_transactions AS landed WHERE landed.id = touched.id
           OFFSET 0) AS landed
     WHERE EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.txid = landed.tx_hash)
           AND NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_transaction_links AS link
                            WHERE link.chain_transaction_id = landed.id)
        OR EXISTS (SELECT 1
                     FROM (SELECT intent.withdrawal_id, intent.blockchain_id FROM public.signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    CROSS JOIN LATERAL (
                          SELECT moved.kind FROM public.withdrawals AS moved WHERE moved.id = intent.withdrawal_id
                          OFFSET 0) AS moved
                    WHERE intent.blockchain_id = landed.blockchain_id AND moved.kind <> 'payout')
           AND NOT EXISTS (SELECT 1 FROM public.ledger_chain_transaction_roles AS visible
                            WHERE visible.chain_transaction_id = landed.id AND visible.role = 'sweep')
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO NOTHING;
END;
$$;

COMMENT ON FUNCTION public.refresh_landings(transaction_ids uuid[]) IS
    'Rule: rebuilds the landing queues of the given transactions: a payout intent''s landing waits to settle, a '
    'Bitcoin sweep intent''s waits to be linked. Mechanism: kept total: the refresh the landing triggers call. It '
    'runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a landed payout '
    'or sweep would never be settled or linked.';

REVOKE ALL ON FUNCTION public.refresh_landings(transaction_ids uuid[]) FROM PUBLIC;
GRANT ALL ON FUNCTION public.refresh_landings(transaction_ids uuid[]) TO fiatless_runtime;
