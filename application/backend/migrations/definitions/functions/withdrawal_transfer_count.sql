-- Rule: counts the transfers of a successful transaction that pay a payout exactly: its asset, amount and destination
--   (and XRPL's tag), from its sender. Two equal Bitcoin outputs are two transfers of one event.
-- Mechanism: read only: withdrawal_transfer_movement and transaction_pays_payout read it.
-- Without it: a payout could settle on a transfer to someone else, or two payouts on one transfer.
CREATE OR REPLACE FUNCTION public.withdrawal_transfer_count(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS bigint
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT count(*)
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_transactions AS landed
        ON landed.id = p_transaction_id
       AND landed.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_assets AS asset
        ON asset.id = withdrawal.chain_asset_id
       AND asset.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_signer_bindings AS signer
        ON signer.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.chain_runtime_identities AS runtime
        ON runtime.blockchain_id = withdrawal.blockchain_id
     CROSS JOIN LATERAL (
        SELECT runtime.namespace IS NULL OR runtime.namespace = 'eip155' AS evm,
               -- A sweep's sender is its deposit address; everything else leaves the treasury.
               COALESCE(withdrawal.source_address, signer.main_address) AS sender,
               CASE WHEN asset.amount_model = 'atomic_integer'
                    THEN withdrawal.amount * power(10::numeric, asset.decimals) END AS atomic) AS payout
     -- Its events and their effects, each by key alone (OFFSET 0), whatever the statistics say.
     CROSS JOIN LATERAL (
        SELECT event.id, event.blockchain_id
          FROM (SELECT * FROM public.chain_events WHERE chain_transaction_id = landed.id OFFSET 0) AS event
         WHERE event.blockchain_id = landed.blockchain_id
           AND event.block_hash = landed.inclusion_block_hash
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized')
           AND (NOT payout.evm OR event.event_kind = CASE asset.standard WHEN 'native' THEN 'evm_native_transfer'
                                                                        ELSE 'evm_erc20_transfer' END)
        OFFSET 0) AS event
     CROSS JOIN LATERAL (
        SELECT 1
          FROM (SELECT * FROM public.chain_effects WHERE event_id = event.id OFFSET 0) AS credit
         WHERE credit.blockchain_id = event.blockchain_id
           AND credit.chain_asset_id = withdrawal.chain_asset_id
           AND credit.kind = 'balance_delta'
           AND credit.amount = withdrawal.amount
           AND CASE WHEN payout.evm THEN lower(credit.address) = lower(withdrawal.destination_address)
                    ELSE credit.address = withdrawal.destination_address END
           AND (payout.atomic IS NULL OR
                CASE WHEN credit.raw_amount ~ '^[1-9][0-9]*$' AND length(credit.raw_amount) <= 78
                     THEN credit.raw_amount::numeric END = payout.atomic)
        OFFSET 0) AS credit
     WHERE withdrawal.id = p_withdrawal_id
       AND landed.succeeded
       AND (runtime.namespace = 'bip122' OR EXISTS (
            SELECT 1
              FROM (SELECT * FROM public.chain_effects WHERE event_id = event.id OFFSET 0) AS debit
             WHERE debit.blockchain_id = event.blockchain_id
               AND debit.chain_asset_id = withdrawal.chain_asset_id
               AND debit.kind = 'balance_delta'
               AND debit.amount = -withdrawal.amount
               AND CASE WHEN payout.evm THEN lower(debit.address) = lower(payout.sender)
                        ELSE debit.address = payout.sender END
               AND (payout.atomic IS NULL OR
                    CASE WHEN debit.raw_amount ~ '^-[1-9][0-9]*$' AND length(debit.raw_amount) <= 79
                         THEN debit.raw_amount::numeric END = -payout.atomic)))
       -- XRPL names a payout by its destination tag and destination as well.
       AND (runtime.namespace IS DISTINCT FROM 'xrpl'
            OR public.xrpl_transfer_names_payout(p_withdrawal_id, p_transaction_id))
$$;

REVOKE ALL ON FUNCTION public.withdrawal_transfer_count(p_withdrawal_id uuid, p_transaction_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.withdrawal_transfer_count(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
