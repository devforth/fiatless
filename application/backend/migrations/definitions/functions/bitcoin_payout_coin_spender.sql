-- Rule: names the transaction that spent a Bitcoin payout's reserved coins and is not one of its own versions nor
--   pays its destination its amount.
-- Mechanism: read only: a helper the payout's checks call.
-- Without it: a payout whose coins went to another spend could not be told from one still waiting.
CREATE OR REPLACE FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT min(spender.tx_hash)
      FROM (
          SELECT later.id, later.tx_hash
            FROM (
                SELECT array_agg('in:' || coin.txid || ':' || coin.vout) AS keys,
                       min((SELECT inclusion_position FROM public.chain_transactions
                             WHERE id = coin.chain_transaction_id)) AS created_at_position
                  FROM public.bitcoin_utxos AS coin
                 -- Every version spends the one reservation.
                 WHERE coin.blockchain_id = checked_blockchain_id AND coin.spent_by_reservation_id = (
                       SELECT version.reservation_id FROM public.bitcoin_transaction_intents AS version
                        WHERE version.withdrawal_id = checked_withdrawal_id
                          AND version.blockchain_id = checked_blockchain_id
                        LIMIT 1)
                HAVING count(*) > 0) AS spent
           -- A coin keeps its first spender for ever, one a reorg took too, so the chain names the one that stands: from
           -- the block that made the coins on, each step by key alone (ORDER BY its index, OFFSET 0).
           CROSS JOIN LATERAL (
               SELECT id, tx_hash FROM public.chain_transactions
                WHERE blockchain_id = checked_blockchain_id AND state = 'confirmed'
                  AND inclusion_position >= spent.created_at_position
                ORDER BY inclusion_position) AS later
           CROSS JOIN LATERAL (
               SELECT id FROM public.chain_events WHERE chain_transaction_id = later.id OFFSET 0) AS event
           WHERE EXISTS (
               SELECT 1 FROM public.chain_effects
                WHERE event_id = event.id AND effect_key = ANY (spent.keys) OFFSET 0)
          OFFSET 0) AS spender
     WHERE NOT EXISTS (
           SELECT 1
             FROM public.bitcoin_transaction_intents AS own
            WHERE own.withdrawal_id = checked_withdrawal_id
              AND own.txid = spender.tx_hash)
       -- A version altered in flight keeps its outputs: one that pays the destination its amount is this payout.
       AND public.withdrawal_transfer_movement(checked_withdrawal_id, spender.id) IS DISTINCT FROM 'paid';
$$;

COMMENT ON FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid) IS
    'Rule: names the transaction that spent a Bitcoin payout''s reserved coins and is not one of its own versions '
    'nor pays its destination its amount. Mechanism: read only: a helper the payout''s checks call. Without it: a '
    'payout whose coins went to another spend could not be told from one still waiting.';

REVOKE ALL ON FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;
