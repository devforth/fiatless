-- Rule: answers whether a signed transaction's window is provably closed: past Tron's expiration, Solana's blockhash or
--   XRPL's last ledger, by a healthy scanner and by the depth it may rewind. NULL for a family with no window.
-- Mechanism: read only: the one place each family's window is read; signed_intent_may_land asks it, and the settlement
--   of a held payment's failed send (internal/outbound/settlement.go), which stays live until its window is closed.
-- Without it: a failed send's bytes, valid again after a reorg, could pay beside the shop's next answer.
CREATE OR REPLACE FUNCTION public.signed_intent_window_closed(intent public.signed_transaction_intents) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT CASE intent.protocol
               WHEN 'tron' THEN public.tron_chain_time_has_passed(intent.blockchain_id, intent.tron_expiration)
               WHEN 'solana' THEN EXISTS (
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
               WHEN 'xrpl' THEN EXISTS (
                   SELECT 1
                     FROM public.chain_sync_checkpoints AS checkpoint
                    WHERE checkpoint.blockchain_id = intent.blockchain_id
                      AND checkpoint.stream = 'live:xrpl:canonical:v1'
                      AND checkpoint.halted_at IS NULL
                      AND checkpoint.scanner_stale IS FALSE
                      AND checkpoint.last_error IS NULL
                      -- One past the last ledger: the scanner may still rewind that one.
                      AND checkpoint.next_position > intent.xrpl_last_ledger_sequence + 1)
           END;
$$;

GRANT ALL ON FUNCTION public.signed_intent_window_closed(intent public.signed_transaction_intents) TO fiatless_runtime;
