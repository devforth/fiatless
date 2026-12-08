-- Rule: answers whether an XRPL payout's signed sends can no longer land: each window closed one ledger past its
--   last ledger and none is on chain.
-- Mechanism: read only: the proof the payout lifecycle check calls before a broadcast payout returns to the queue.
-- Without it: a payout could be signed again while its first transaction can still land, and be paid twice.
CREATE OR REPLACE FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'xrpl'
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'xrpl'
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:xrpl:canonical:v1'
                             AND checkpoint.halted_at IS NULL
                             AND checkpoint.scanner_stale IS FALSE
                             AND checkpoint.last_error IS NULL
                             -- One past the last ledger: the scanner may still rewind that one.
                             AND checkpoint.next_position > intent.xrpl_last_ledger_sequence + 1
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
                  AND signed.protocol = 'xrpl'
           );
$$;

COMMENT ON FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) IS
    'Rule: answers whether an XRPL payout''s signed sends can no longer land: each window closed one ledger past '
    'its last ledger and none is on chain. Mechanism: read only: the proof the payout lifecycle check calls before '
    'a broadcast payout returns to the queue. Without it: a payout could be signed again while its first '
    'transaction can still land, and be paid twice.';

REVOKE ALL ON FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;
