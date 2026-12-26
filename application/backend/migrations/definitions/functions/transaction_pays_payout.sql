-- Rule: answers whether a transaction has a transfer for this payout: more that pay it exactly than other confirmed
--   payouts of the same asset, amount, destination and tag linked to it. One transfer pays one payout.
-- Mechanism: read only: the hold on a payout an outflow paid and the checks that end a payout on a transaction read it.
-- Without it: two payouts could stand on one transfer, or a payout a transaction paid could be sent again.
CREATE OR REPLACE FUNCTION public.transaction_pays_payout(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT public.withdrawal_transfer_count(p_withdrawal_id, p_transaction_id) > (
        SELECT count(*)
          FROM (SELECT * FROM public.withdrawals WHERE chain_transaction_id = p_transaction_id OFFSET 0) AS linked
          JOIN public.withdrawals AS payout ON payout.id = p_withdrawal_id
          LEFT JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = payout.blockchain_id
         WHERE linked.id <> payout.id
           AND linked.kind = 'payout'
           AND linked.status = 'confirmed'
           AND linked.chain_asset_id = payout.chain_asset_id
           AND linked.amount = payout.amount
           AND public.effect_address_spelling(runtime.namespace, linked.destination_address)
               = public.effect_address_spelling(runtime.namespace, payout.destination_address)
           AND linked.destination_tag IS NOT DISTINCT FROM payout.destination_tag)
$$;

REVOKE ALL ON FUNCTION public.transaction_pays_payout(p_withdrawal_id uuid, p_transaction_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.transaction_pays_payout(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
