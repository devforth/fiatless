-- Rule: a payout's network-fee posting is the native fee its transaction paid, in display and atomic units alike,
--   on a receipt that confirmed the payout or failed it in protocol execution, sent by this system's signer by its
--   family's proof, beside the signer's fee effect on a family that records one.
-- Mechanism: re-check only, deferred to commit: one CASE names each family's sender proof and fee effect, the named
--   dispatch point for family rules in this check.
-- Without it: a payout could charge the treasury a fee another sender paid, or a fee the chain never took.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_fee_posting(posting public.ledger_postings,
    payout_status text, payout_failure_code text, spend_id uuid, spend_fee numeric, spend_raw_fee text,
    spend_sender text, network_namespace text, signer_address text) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    -- Only EVM folds case: base58check and bech32 are case-significant.
    folds_case boolean := FALSE;
    -- The fee as its own effect on the payer; UTXO and XRPL successes carry none, so the fee equality is the proof.
    fee_event_kind text;
    sender_proved boolean;
    spend_outcome boolean;
    native_decimals integer;
BEGIN
    CASE network_namespace
    WHEN 'eip155' THEN
        folds_case := TRUE;
        fee_event_kind := 'evm_transaction_fee';
        sender_proved := public.evm_withdrawal_fee_sender_proved(spend_sender, signer_address);
    WHEN 'tron' THEN
        fee_event_kind := 'tron_transaction_fee';
        sender_proved := public.tron_withdrawal_fee_sender_proved(spend_sender, signer_address);
    WHEN 'solana' THEN
        fee_event_kind := 'solana_transaction_fee';
        sender_proved := public.solana_withdrawal_fee_sender_proved(spend_sender, signer_address);
    WHEN 'xrpl' THEN
        sender_proved := public.xrpl_withdrawal_fee_sender_proved(spend_sender, signer_address);
    WHEN 'bip122' THEN
        sender_proved := public.bitcoin_withdrawal_fee_sender_proved(posting.withdrawal_id, posting.blockchain_id,
            spend_id, signer_address);
    ELSE
        -- A family without its own proof settles no fee.
        sender_proved := FALSE;
    END CASE;

    -- A Tron success that moved nothing failed: its fee posts beside a failed payout.
    spend_outcome := public.withdrawal_transaction_outcome(posting.withdrawal_id, spend_id);
    IF NOT sender_proved OR
       spend_outcome IS NULL OR
       NOT (
           (payout_status = 'confirmed' AND spend_outcome = TRUE) OR
           (payout_status = 'failed' AND spend_outcome = FALSE AND
            payout_failure_code = 'protocol_execution_failed')
       ) THEN
        RAISE EXCEPTION 'fee settlement requires a bound-signer confirmed or protocol-failed receipt'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.decimals
      INTO native_decimals
      FROM public.chain_assets AS asset
     WHERE asset.id = posting.chain_asset_id
       AND asset.blockchain_id = posting.blockchain_id
       AND asset.standard = 'native'
       AND asset.amount_model = 'atomic_integer';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal network-fee settlement must use the network native asset'
            USING ERRCODE = '23514';
    END IF;
    IF spend_fee IS NULL OR spend_fee <= 0 OR
       posting.amount IS DISTINCT FROM spend_fee THEN
        RAISE EXCEPTION 'withdrawal network-fee posting must equal the linked confirmed transaction fee'
            USING ERRCODE = '23514';
    END IF;
    -- A decimal integer of at most 78 digits, equal to the display fee in the native asset's atomic units.
    IF spend_raw_fee IS NULL OR length(spend_raw_fee) > 78 OR
       spend_raw_fee !~ '^(0|[1-9][0-9]*)$' OR
       (CASE WHEN length(spend_raw_fee) <= 78 AND spend_raw_fee ~ '^(0|[1-9][0-9]*)$' THEN
            spend_raw_fee::numeric IS DISTINCT FROM spend_fee * power(10::numeric, native_decimals)
        END) THEN
        RAISE EXCEPTION 'linked transaction fee raw/display values are inconsistent'
            USING ERRCODE = '23514';
    END IF;
    IF fee_event_kind IS NOT NULL AND NOT EXISTS (
        SELECT 1
          FROM public.chain_events AS event
          JOIN public.chain_effects AS effect
            ON effect.event_id = event.id
           AND effect.blockchain_id = event.blockchain_id
         WHERE event.chain_transaction_id = spend_id
           AND event.blockchain_id = posting.blockchain_id
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized')
           AND event.event_kind = fee_event_kind
           AND effect.chain_asset_id = posting.chain_asset_id
           AND effect.kind = 'fee'
           AND (CASE WHEN folds_case THEN lower(effect.address) ELSE effect.address END)
               = (CASE WHEN folds_case THEN lower(signer_address) ELSE signer_address END)
           AND effect.amount = -spend_fee
           AND effect.raw_amount = '-' || spend_raw_fee
    ) THEN
        RAISE EXCEPTION 'fee settlement requires the exact canonical signer fee effect'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_fee_posting(posting public.ledger_postings, payout_status text, payout_failure_code text, spend_id uuid, spend_fee numeric, spend_raw_fee text, spend_sender text, network_namespace text, signer_address text) IS
    'Rule: a payout''s network-fee posting is the native fee its transaction paid, in display and atomic units '
    'alike, on a receipt that confirmed the payout or failed it in protocol execution, sent by this system''s '
    'signer by its family''s proof, beside the signer''s fee effect on a family that records one. Mechanism: '
    're-check only, deferred to commit: one CASE names each family''s sender proof and fee effect, the named '
    'dispatch point for family rules in this check. Without it: a payout could charge the treasury a fee another '
    'sender paid, or a fee the chain never took.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_fee_posting(posting public.ledger_postings, payout_status text, payout_failure_code text, spend_id uuid, spend_fee numeric, spend_raw_fee text, spend_sender text, network_namespace text, signer_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_fee_posting(posting public.ledger_postings, payout_status text, payout_failure_code text, spend_id uuid, spend_fee numeric, spend_raw_fee text, spend_sender text, network_namespace text, signer_address text) TO fiatless_runtime;
