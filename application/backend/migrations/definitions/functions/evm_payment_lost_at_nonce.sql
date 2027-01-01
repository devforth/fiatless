-- Rule: names the transaction this address sent at this EVM nonce that a payout is confirmed on and a reorg took: the
--   payout's one payment, which may land again. Not once a transaction the payout signed is on chain, unless that one
--   did not pay it.
-- Mechanism: read only: the fill door, its schema check, the lane that signs and sends a fill and the view of waiting
--   nonces ask it.
-- Without it: a fill would cancel a payment made by hand, and its payout would stay confirmed with nobody paid.
CREATE OR REPLACE FUNCTION public.evm_payment_lost_at_nonce(p_blockchain_id uuid, p_address text, p_nonce numeric) RETURNS text
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT lost.tx_hash
      FROM (SELECT id, tx_hash, sender_address, metadata FROM public.chain_transactions
             WHERE blockchain_id = p_blockchain_id AND state = 'reverted' OFFSET 0) AS lost
     WHERE lost.sender_address = p_address AND lost.metadata -> 'nonce' = to_jsonb(p_nonce)
       AND EXISTS (SELECT 1 FROM (SELECT id, status FROM public.withdrawals
                                   WHERE chain_transaction_id = lost.id OFFSET 0) AS payout
                    WHERE payout.status = 'confirmed'
                      -- Its own transaction paid it since: this one would pay a second time, and a fill stops that.
                      AND NOT EXISTS (
                          SELECT 1 FROM (SELECT tx_hash FROM public.signed_transaction_intents
                                          WHERE withdrawal_id = payout.id OFFSET 0) AS own
                            JOIN public.chain_transactions AS landed
                              ON landed.blockchain_id = p_blockchain_id AND landed.tx_hash = own.tx_hash
                           WHERE landed.state <> 'reverted'
                             AND public.withdrawal_transaction_outcome(payout.id, landed.id) IS DISTINCT FROM FALSE))
     LIMIT 1
$$;

REVOKE ALL ON FUNCTION public.evm_payment_lost_at_nonce(p_blockchain_id uuid, p_address text, p_nonce numeric) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_payment_lost_at_nonce(p_blockchain_id uuid, p_address text, p_nonce numeric) TO fiatless_runtime;
GRANT ALL ON FUNCTION public.evm_payment_lost_at_nonce(p_blockchain_id uuid, p_address text, p_nonce numeric) TO fiatless_admin;
