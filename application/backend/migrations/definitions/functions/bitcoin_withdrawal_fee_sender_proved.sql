-- Rule: a Bitcoin payout's fee was paid by this system: it signed this txid for this payout, or, where a restore
--   lost the intent, a recovery matched the payout to this transfer and every coin it spent was the treasury's.
-- Mechanism: re-check only: reads the signed intent, or the recovery's decision and the transfer's spent coins; the
--   fee posting's check calls it.
-- Without it: a UTXO transaction has no single sender, so the treasury could post the fee of a spend it never
--   signed, or every Bitcoin fee would be refused.
CREATE OR REPLACE FUNCTION public.bitcoin_withdrawal_fee_sender_proved(checked_withdrawal_id uuid,
    checked_blockchain_id uuid, spend_id uuid, signer_address text) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.bitcoin_transaction_intents AS intent
          JOIN public.chain_transactions AS spend
            ON spend.id = spend_id
           AND spend.blockchain_id = checked_blockchain_id
         WHERE intent.withdrawal_id = checked_withdrawal_id
           AND intent.blockchain_id = checked_blockchain_id
           AND intent.txid = spend.tx_hash
    ) OR (
        EXISTS (
            SELECT 1
              FROM public.recovery_outflow_decisions AS decision
             WHERE decision.withdrawal_id = checked_withdrawal_id
               AND decision.chain_transaction_id = spend_id
               AND decision.decision = 'payout'
        ) AND NOT EXISTS (
            SELECT 1
              FROM public.chain_events AS event
              JOIN public.chain_effects AS spent
                ON spent.event_id = event.id
               AND spent.blockchain_id = event.blockchain_id
             WHERE event.chain_transaction_id = spend_id
               AND event.blockchain_id = checked_blockchain_id
               AND event.status = 'canonical'
               AND spent.amount < 0
               AND spent.address IS DISTINCT FROM signer_address
        )
    )
$$;

COMMENT ON FUNCTION public.bitcoin_withdrawal_fee_sender_proved(checked_withdrawal_id uuid, checked_blockchain_id uuid, spend_id uuid, signer_address text) IS
    'Rule: a Bitcoin payout''s fee was paid by this system: it signed this txid for this payout, or, where a '
    'restore lost the intent, a recovery matched the payout to this transfer and every coin it spent was the '
    'treasury''s. Mechanism: re-check only: reads the signed intent, or the recovery''s decision and the '
    'transfer''s spent coins; the fee posting''s check calls it. Without it: a UTXO transaction has no single '
    'sender, so the treasury could post the fee of a spend it never signed, or every Bitcoin fee would be refused.';

REVOKE ALL ON FUNCTION public.bitcoin_withdrawal_fee_sender_proved(checked_withdrawal_id uuid, checked_blockchain_id uuid, spend_id uuid, signer_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.bitcoin_withdrawal_fee_sender_proved(checked_withdrawal_id uuid, checked_blockchain_id uuid, spend_id uuid, signer_address text) TO fiatless_runtime;
