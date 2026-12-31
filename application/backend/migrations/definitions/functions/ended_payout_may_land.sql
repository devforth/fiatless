-- Rule: answers whether an ended payout, sweep or gas top-up may still land: nothing it signed is on chain, and nothing
--   proves all of it dead.
-- Mechanism: read only: the hold on a failed payout's repeat, the EVM nonce fill, the alert, the treasury count, and
--   every sweep, gas top-up and held payment that waits for an earlier send ask it.
-- Without it: once a reorg takes a transaction or a proof, a repeat could be sent while the first may still pay.
CREATE OR REPLACE FUNCTION public.ended_payout_may_land(p_withdrawal_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1 FROM public.withdrawals WHERE id = p_withdrawal_id AND status IN ('confirmed', 'failed'))
       -- The first at or after its unique key: on stale statistics a join reads the network's every transaction.
       AND NOT EXISTS (
               SELECT 1
                 FROM (SELECT blockchain_id, tx_hash FROM public.signed_transaction_intents
                        WHERE withdrawal_id = p_withdrawal_id OFFSET 0) AS own
                CROSS JOIN LATERAL (
                      SELECT blockchain_id, tx_hash, state FROM public.chain_transactions AS nearest
                       WHERE (nearest.blockchain_id, nearest.tx_hash) >= (own.blockchain_id, own.tx_hash)
                       ORDER BY nearest.blockchain_id, nearest.tx_hash
                       LIMIT 1) AS landed
                WHERE landed.blockchain_id = own.blockchain_id AND landed.tx_hash = own.tx_hash
                  AND landed.state <> 'reverted')
       AND NOT public.payout_can_land_no_more(p_withdrawal_id)
$$;

GRANT ALL ON FUNCTION public.ended_payout_may_land(p_withdrawal_id uuid) TO fiatless_runtime;
