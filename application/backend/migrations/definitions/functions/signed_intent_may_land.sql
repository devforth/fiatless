-- Rule: answers whether a signed transaction can still pay: it is on chain, or nothing proves its window closed
--   (signed_intent_window_closed). A transaction of a family with no window has none to close.
-- Mechanism: read only: signed_sends_are_provably_absent and reject_second_live_send ask it.
-- Without it: a payout could be signed again while its first transaction can still land, and be paid twice.
CREATE OR REPLACE FUNCTION public.signed_intent_may_land(intent public.signed_transaction_intents) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    -- The window first: a payout in flight reads no transaction. Then the first at or after its key: on stale
    -- statistics a plain probe reads the network's every transaction.
    SELECT public.signed_intent_window_closed(intent) IS NOT TRUE OR EXISTS (
               SELECT 1
                 FROM (SELECT nearest.blockchain_id, nearest.tx_hash, nearest.state
                         FROM public.chain_transactions AS nearest
                        WHERE (nearest.blockchain_id, nearest.tx_hash) >= (intent.blockchain_id, intent.tx_hash)
                        ORDER BY nearest.blockchain_id, nearest.tx_hash
                        LIMIT 1) AS landed
                WHERE landed.blockchain_id = intent.blockchain_id
                  AND landed.tx_hash = intent.tx_hash
                  AND landed.state <> 'reverted');
$$;

GRANT ALL ON FUNCTION public.signed_intent_may_land(intent public.signed_transaction_intents) TO fiatless_runtime;
