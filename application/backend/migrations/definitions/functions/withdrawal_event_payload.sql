-- Rule: builds a payout webhook's data object from the payout row.
-- Mechanism: read only: the lifecycle event function calls it.
-- Without it: payout events could differ in shape from what the docs promise.
CREATE OR REPLACE FUNCTION public.withdrawal_event_payload(withdrawal public.withdrawals) RETURNS jsonb
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT jsonb_strip_nulls(jsonb_build_object(
        'payout_id', withdrawal.id::text,
        'external_id', withdrawal.external_id,
        'network_id', withdrawal.blockchain_id::text,
        'network', (SELECT chain.code FROM public.blockchains AS blockchain
                      JOIN public.chains AS chain ON chain.id = blockchain.chain_id
                     WHERE blockchain.id = withdrawal.blockchain_id),
        'asset_id', withdrawal.chain_asset_id::text,
        'asset', (SELECT coin.code FROM public.chain_assets AS asset
                    JOIN public.coins AS coin ON coin.id = asset.coin_id
                   WHERE asset.id = withdrawal.chain_asset_id),
        'amount', withdrawal.amount::text,
        'status', withdrawal.status,
        'approval_reason', withdrawal.approval_reason,
        'transaction_id', withdrawal.chain_transaction_id::text,
        'tx_hash', withdrawal.tx_hash,
        'failure', CASE WHEN withdrawal.failure_code IS NOT NULL THEN jsonb_build_object(
            'code', withdrawal.failure_code, 'message', withdrawal.failure_message) END
    ));
$$;

COMMENT ON FUNCTION public.withdrawal_event_payload(withdrawal public.withdrawals) IS
    'Rule: builds a payout webhook''s data object from the payout row. Mechanism: read only: the lifecycle event '
    'function calls it. Without it: payout events could differ in shape from what the docs promise.';

REVOKE ALL ON FUNCTION public.withdrawal_event_payload(withdrawal public.withdrawals) FROM PUBLIC;
GRANT ALL ON FUNCTION public.withdrawal_event_payload(withdrawal public.withdrawals) TO fiatless_runtime;
