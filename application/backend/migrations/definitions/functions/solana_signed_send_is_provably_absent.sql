-- Rule: answers whether a Solana payout's signed sends can no longer land: every blockhash expired past the depth
--   the scanner may rewind, and none is on chain.
-- Mechanism: read only: the proof the payout lifecycle check calls before a broadcast payout returns to the queue.
-- Without it: a payout could be signed again while its first transaction can still land, and be paid twice.
CREATE OR REPLACE FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'solana'
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'solana'
                  AND NOT EXISTS (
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
                             AND (block.metadata->>'block_height')::bigint > intent.solana_last_valid_block_height + 32
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'solana'
           );
$$;

COMMENT ON FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) IS
    'Rule: answers whether a Solana payout''s signed sends can no longer land: every blockhash expired past the '
    'depth the scanner may rewind, and none is on chain. Mechanism: read only: the proof the payout lifecycle check'
    ' calls before a broadcast payout returns to the queue. Without it: a payout could be signed again while its '
    'first transaction can still land, and be paid twice.';

REVOKE ALL ON FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;
