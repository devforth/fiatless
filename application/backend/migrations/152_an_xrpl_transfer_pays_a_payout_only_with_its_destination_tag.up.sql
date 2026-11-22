BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- An XRPL transfer pays a payout only when it names the payout's destination tag and its destination.
--
-- withdrawal_transfer_movement matched an XRPL transfer by asset, amount and address alone, and for an issuer
-- redemption by the treasury's debit alone. An exchange names its customers by tag on one address, so two restored
-- payouts of one amount to it with tags A and B were both offered as paid by the one transfer with tag A
-- (recovery-match-payout), and a redemption was offered as paid by a payment of that amount to anyone.
--
-- The decoder stores the tag a transaction named in chain_transactions.metadata: {"destination_tag": n}, or null for
-- none. A row recorded before this release has no key: its tag is unknown and it pays no payout on its tag. The
-- payout's own signed transaction is its by its hash, whatever the row records.
--
-- The rule is XRPL's, so the shared function reaches it by name (CONTRIBUTING.md), and its text below is the catalog's
-- (pg_get_functiondef on a database built to the version before this one) with that one arm added.

CREATE FUNCTION public.xrpl_transfer_names_payout(p_withdrawal_id uuid, p_transaction_id uuid)
 RETURNS boolean
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog'
AS $function$
    SELECT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                WHERE signed.withdrawal_id = withdrawal.id
                  AND signed.blockchain_id = landed.blockchain_id
                  AND signed.tx_hash = landed.tx_hash)
        -- A row with no key reads NULL here, which matches nothing.
        OR (landed.metadata -> 'destination_tag' = COALESCE(to_jsonb(withdrawal.destination_tag), 'null'::jsonb)
            AND landed.recipient_address = withdrawal.destination_address)
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_transactions AS landed
        ON landed.id = p_transaction_id
       AND landed.blockchain_id = withdrawal.blockchain_id
     WHERE withdrawal.id = p_withdrawal_id
$function$;

GRANT EXECUTE ON FUNCTION public.xrpl_transfer_names_payout(uuid, uuid) TO fiatless_runtime;

CREATE OR REPLACE FUNCTION public.withdrawal_transfer_movement(p_withdrawal_id uuid, p_transaction_id uuid)
 RETURNS text
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog'
AS $function$
    SELECT CASE
           WHEN NOT landed.succeeded THEN 'failed'
           WHEN EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status = 'canonical'
                   AND event.finality IN ('confirmed', 'finalized')
                   AND (NOT payout.evm OR event.event_kind = CASE asset.standard WHEN 'native' THEN 'evm_native_transfer'
                                                                                ELSE 'evm_erc20_transfer' END)
                   AND (payout.issuer = withdrawal.destination_address OR EXISTS (
                        SELECT 1
                          FROM public.chain_effects AS credit
                         WHERE credit.event_id = event.id
                           AND credit.blockchain_id = event.blockchain_id
                           AND credit.chain_asset_id = withdrawal.chain_asset_id
                           AND credit.kind = 'balance_delta'
                           AND credit.amount = withdrawal.amount
                           AND CASE WHEN payout.evm THEN lower(credit.address) = lower(withdrawal.destination_address)
                                    ELSE credit.address = withdrawal.destination_address END
                           AND (payout.atomic IS NULL OR
                                CASE WHEN credit.raw_amount ~ '^[1-9][0-9]*$' AND length(credit.raw_amount) <= 78
                                     THEN credit.raw_amount::numeric END = payout.atomic)))
                   AND (runtime.namespace = 'bip122' OR payout.issuer = signer.main_address OR EXISTS (
                        SELECT 1
                          FROM public.chain_effects AS debit
                         WHERE debit.event_id = event.id
                           AND debit.blockchain_id = event.blockchain_id
                           AND debit.chain_asset_id = withdrawal.chain_asset_id
                           AND debit.kind = 'balance_delta'
                           AND debit.amount = -withdrawal.amount
                           AND CASE WHEN payout.evm THEN lower(debit.address) = lower(signer.main_address)
                                    ELSE debit.address = signer.main_address END
                           AND (payout.atomic IS NULL OR
                                CASE WHEN debit.raw_amount ~ '^-[1-9][0-9]*$' AND length(debit.raw_amount) <= 79
                                     THEN debit.raw_amount::numeric END = -payout.atomic))))
                -- XRPL names a payout by its destination tag and destination as well.
                AND (runtime.namespace IS DISTINCT FROM 'xrpl'
                     OR public.xrpl_transfer_names_payout(p_withdrawal_id, p_transaction_id))
           THEN 'paid'
           WHEN public.withdrawal_transfer_shortfall(p_withdrawal_id, p_transaction_id) IS NOT NULL THEN 'short'
           -- Only a decoder whose allowlist revision held the asset can show that none of it moved; revisions only grow.
           WHEN EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status <> 'orphaned'
                   AND event.allowlist_revision >= asset.registered_revision
           ) AND NOT EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                  JOIN public.chain_effects AS moved
                    ON moved.event_id = event.id
                   AND moved.blockchain_id = event.blockchain_id
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status <> 'orphaned'
                   AND moved.chain_asset_id = withdrawal.chain_asset_id
                   AND moved.kind = 'balance_delta')
           THEN 'nothing'
           ELSE 'unclear'
           END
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
               CASE WHEN asset.standard = 'xrpl_issued' THEN asset.identity ->> 'issuer' END AS issuer,
               CASE WHEN asset.amount_model = 'atomic_integer'
                    THEN withdrawal.amount * power(10::numeric, asset.decimals) END AS atomic) AS payout
     WHERE withdrawal.id = p_withdrawal_id
       AND landed.succeeded IS NOT NULL
$function$;

COMMIT;
