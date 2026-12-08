-- Rule: answers how much less than its amount a payout's transaction delivered.
-- Mechanism: read only: a helper the shortfall incident and settlement read.
-- Without it: a short transfer could settle as paid in full.
CREATE OR REPLACE FUNCTION public.withdrawal_transfer_shortfall(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS numeric
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT moved.credited - withdrawal.amount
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
        SELECT COALESCE(sum(effect.amount) FILTER (WHERE
                   CASE WHEN runtime.namespace IS NULL OR runtime.namespace = 'eip155'
                        THEN lower(effect.address) = lower(signer.main_address)
                        ELSE effect.address = signer.main_address END), 0) AS debited,
               COALESCE(sum(effect.amount) FILTER (WHERE
                   CASE WHEN runtime.namespace IS NULL OR runtime.namespace = 'eip155'
                        THEN lower(effect.address) = lower(withdrawal.destination_address)
                        ELSE effect.address = withdrawal.destination_address END), 0) AS credited
          FROM public.chain_events AS event
          JOIN public.chain_effects AS effect
            ON effect.event_id = event.id
           AND effect.blockchain_id = event.blockchain_id
         WHERE event.chain_transaction_id = landed.id
           AND event.blockchain_id = landed.blockchain_id
           AND event.block_hash = landed.inclusion_block_hash
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized')
           AND effect.chain_asset_id = withdrawal.chain_asset_id
           AND effect.kind = 'balance_delta') AS moved
     WHERE withdrawal.id = p_withdrawal_id
       AND landed.succeeded
       AND runtime.namespace IS DISTINCT FROM 'bip122'
       AND NOT (asset.standard = 'xrpl_issued' AND
                asset.identity ->> 'issuer' IN (signer.main_address, withdrawal.destination_address))
       AND moved.debited = -withdrawal.amount
       AND moved.credited > 0
       AND moved.credited < withdrawal.amount
$$;

COMMENT ON FUNCTION public.withdrawal_transfer_shortfall(p_withdrawal_id uuid, p_transaction_id uuid) IS
    'Rule: answers how much less than its amount a payout''s transaction delivered. Mechanism: read only: a helper '
    'the shortfall incident and settlement read. Without it: a short transfer could settle as paid in full.';

REVOKE ALL ON FUNCTION public.withdrawal_transfer_shortfall(p_withdrawal_id uuid, p_transaction_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.withdrawal_transfer_shortfall(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
