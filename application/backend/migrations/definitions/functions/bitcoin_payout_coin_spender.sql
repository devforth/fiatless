-- Rule: names the transaction that spent a Bitcoin payout's reserved coins and is not one of its own versions nor
--   pays its destination its amount.
-- Mechanism: read only: a helper the payout's checks call.
-- Without it: a payout whose coins went to another spend could not be told from one still waiting.
CREATE OR REPLACE FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT min(coin.spent_by_txid)
      FROM public.bitcoin_transaction_intents AS version
      JOIN public.bitcoin_utxos AS coin
        ON coin.spent_by_reservation_id = version.reservation_id
       AND coin.blockchain_id = version.blockchain_id
      JOIN public.chain_transactions AS spender
        ON spender.blockchain_id = coin.blockchain_id
       AND spender.tx_hash = coin.spent_by_txid
       AND spender.state = 'confirmed'
     WHERE version.withdrawal_id = checked_withdrawal_id
       AND version.blockchain_id = checked_blockchain_id
       AND NOT EXISTS (
           SELECT 1
             FROM public.bitcoin_transaction_intents AS own
            WHERE own.withdrawal_id = checked_withdrawal_id
              AND own.txid = coin.spent_by_txid)
       -- A version altered in flight keeps its outputs: one that pays the destination its amount is this payout.
       AND public.withdrawal_transfer_movement(checked_withdrawal_id, spender.id) IS DISTINCT FROM 'paid';
$$;

COMMENT ON FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid) IS
    'Rule: names the transaction that spent a Bitcoin payout''s reserved coins and is not one of its own versions '
    'nor pays its destination its amount. Mechanism: read only: a helper the payout''s checks call. Without it: a '
    'payout whose coins went to another spend could not be told from one still waiting.';

REVOKE ALL ON FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.bitcoin_payout_coin_spender(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;
