-- Rule: answers whether a signed transaction can still pay: it is on chain, or nothing proves its window closed: past
--   Tron's expiration, Solana's blockhash or XRPL's last ledger, by a healthy scanner and by the depth it may rewind.
--   A transaction of any other family has no window.
-- Mechanism: read only: the one place each family's window is read; signed_sends_are_provably_absent and
--   reject_second_live_send ask it.
-- Without it: a payout could be signed again while its first transaction can still land, and be paid twice.
CREATE OR REPLACE FUNCTION public.signed_intent_may_land(intent public.signed_transaction_intents) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    -- The window first: a payout in flight reads no transaction. Then the first at or after its key: on stale
    -- statistics a plain probe reads the network's every transaction.
    SELECT CASE intent.protocol
               WHEN 'tron' THEN NOT public.tron_chain_time_has_passed(intent.blockchain_id, intent.tron_expiration)
               WHEN 'solana' THEN NOT EXISTS (
                   SELECT 1
                     FROM public.chain_sync_checkpoints AS checkpoint
                     JOIN public.chain_blocks AS block
                       ON block.id = checkpoint.last_block_id
                      AND block.blockchain_id = checkpoint.blockchain_id
                      AND block.status = 'canonical'
                    WHERE checkpoint.blockchain_id = intent.blockchain_id
                      AND checkpoint.stream = 'live:solana:canonical:v1'
                      AND checkpoint.halted_at IS NULL
                      AND checkpoint.scanner_stale IS FALSE
                      AND checkpoint.last_error IS NULL
                      -- Past the expiry by the 32 blocks the scanner may rewind.
                      AND (block.metadata->>'block_height')::bigint > intent.solana_last_valid_block_height + 32)
               WHEN 'xrpl' THEN NOT EXISTS (
                   SELECT 1
                     FROM public.chain_sync_checkpoints AS checkpoint
                    WHERE checkpoint.blockchain_id = intent.blockchain_id
                      AND checkpoint.stream = 'live:xrpl:canonical:v1'
                      AND checkpoint.halted_at IS NULL
                      AND checkpoint.scanner_stale IS FALSE
                      AND checkpoint.last_error IS NULL
                      -- One past the last ledger: the scanner may still rewind that one.
                      AND checkpoint.next_position > intent.xrpl_last_ledger_sequence + 1)
               ELSE TRUE
           END OR EXISTS (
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

COMMENT ON FUNCTION public.signed_intent_may_land(intent public.signed_transaction_intents) IS
    'Rule: answers whether a signed transaction can still pay: it is on chain, or nothing proves its window closed: '
    'past Tron''s expiration, Solana''s blockhash or XRPL''s last ledger, by a healthy scanner and by the depth it '
    'may rewind. A transaction of any other family has no window. Mechanism: read only: the one place each family''s '
    'window is read; signed_sends_are_provably_absent and reject_second_live_send ask it. Without it: a payout could '
    'be signed again while its first transaction can still land, and be paid twice.';

REVOKE ALL ON FUNCTION public.signed_intent_may_land(intent public.signed_transaction_intents) FROM PUBLIC;
GRANT ALL ON FUNCTION public.signed_intent_may_land(intent public.signed_transaction_intents) TO fiatless_runtime;
