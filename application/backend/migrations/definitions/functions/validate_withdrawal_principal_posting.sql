-- Rule: a payout's principal posting is its confirmed amount of its own asset, and its transaction paid that
--   transfer exactly; on EVM, a successful transaction the bound signer sent, of a native or ERC-20 asset.
-- Mechanism: re-check only, deferred to commit: judges the facts the settlement posting read, and the paired
--   transfer effects through withdrawal_transfer_delivered.
-- Without it: a payout could debit its customer for an amount, asset or transfer the chain did not carry.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_principal_posting(posting public.ledger_postings,
    payout_status text, payout_asset uuid, payout_amount numeric, spend_id uuid, spend_succeeded boolean,
    spend_sender text, network_namespace text, signer_address text, asset_standard text) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF payout_status <> 'confirmed' OR
       posting.chain_asset_id IS DISTINCT FROM payout_asset OR
       posting.amount IS DISTINCT FROM payout_amount THEN
        RAISE EXCEPTION 'withdrawal principal settlement must match one confirmed withdrawal asset and amount exactly'
            USING ERRCODE = '23514';
    END IF;
    IF network_namespace = 'eip155' AND (
       spend_succeeded IS DISTINCT FROM TRUE OR
       signer_address IS NULL OR
       lower(spend_sender) IS DISTINCT FROM lower(signer_address) OR
       asset_standard NOT IN ('native', 'evm_erc20')) THEN
        RAISE EXCEPTION 'EVM principal settlement requires a successful bound-signer transaction'
            USING ERRCODE = '23514';
    END IF;
    -- Every family pays by its transfer: its paired effects, a shortfall beside its incident, or a ruling.
    IF NOT public.withdrawal_transfer_delivered(posting.withdrawal_id, spend_id) THEN
        RAISE EXCEPTION '% principal settlement requires exact canonical paired transfer effects',
            CASE network_namespace WHEN 'eip155' THEN 'EVM' WHEN 'tron' THEN 'Tron'
                                   WHEN 'solana' THEN 'Solana' WHEN 'xrpl' THEN 'XRPL'
                                   WHEN 'bip122' THEN 'Bitcoin' ELSE network_namespace END
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_principal_posting(posting public.ledger_postings, payout_status text, payout_asset uuid, payout_amount numeric, spend_id uuid, spend_succeeded boolean, spend_sender text, network_namespace text, signer_address text, asset_standard text) IS
    'Rule: a payout''s principal posting is its confirmed amount of its own asset, and its transaction paid that '
    'transfer exactly; on EVM, a successful transaction the bound signer sent, of a native or ERC-20 asset. '
    'Mechanism: re-check only, deferred to commit: judges the facts the settlement posting read, and the paired '
    'transfer effects through withdrawal_transfer_delivered. Without it: a payout could debit its customer for an '
    'amount, asset or transfer the chain did not carry.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_principal_posting(posting public.ledger_postings, payout_status text, payout_asset uuid, payout_amount numeric, spend_id uuid, spend_succeeded boolean, spend_sender text, network_namespace text, signer_address text, asset_standard text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_principal_posting(posting public.ledger_postings, payout_status text, payout_asset uuid, payout_amount numeric, spend_id uuid, spend_succeeded boolean, spend_sender text, network_namespace text, signer_address text, asset_standard text) TO fiatless_runtime;
