-- Rule: a Bitcoin payout's fee was paid by this system: it signed this txid for this payout.
-- Mechanism: re-check only: reads the signed intent; the fee posting's check calls it.
-- Without it: a UTXO transaction has no single sender, so the treasury could post the fee of a spend it never
--   signed, or every Bitcoin fee would be refused.
DROP FUNCTION IF EXISTS public.bitcoin_withdrawal_fee_sender_proved(uuid, uuid, uuid, text);
CREATE OR REPLACE FUNCTION public.bitcoin_withdrawal_fee_sender_proved(checked_withdrawal_id uuid,
    checked_blockchain_id uuid, spend_id uuid) RETURNS boolean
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
    )
$$;

REVOKE ALL ON FUNCTION public.bitcoin_withdrawal_fee_sender_proved(checked_withdrawal_id uuid, checked_blockchain_id uuid, spend_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.bitcoin_withdrawal_fee_sender_proved(checked_withdrawal_id uuid, checked_blockchain_id uuid, spend_id uuid) TO fiatless_runtime;
