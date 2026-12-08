-- Rule: answers whether a Tron payout's signed sends can no longer land: each expired by the chain's time and none
--   is on chain.
-- Mechanism: read only: the proof the payout lifecycle check calls before a broadcast payout returns to the queue.
-- Without it: a payout could be signed again while its first transaction can still land, and be paid twice.
CREATE OR REPLACE FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'tron'
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'tron'
                  AND NOT public.tron_chain_time_has_passed(intent.blockchain_id, intent.tron_expiration)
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
                  AND signed.protocol = 'tron'
           );
$$;

COMMENT ON FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) IS
    'Rule: answers whether a Tron payout''s signed sends can no longer land: each expired by the chain''s time and '
    'none is on chain. Mechanism: read only: the proof the payout lifecycle check calls before a broadcast payout '
    'returns to the queue. Without it: a payout could be signed again while its first transaction can still land, '
    'and be paid twice.';

REVOKE ALL ON FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;
