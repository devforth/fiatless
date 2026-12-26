-- Rule: answers whether nothing a payout signed can land any more: it signed nothing and holds no EVM nonce, or its
--   family proves it: another transaction took its nonce or spent one of its coins, or its window closed.
-- Mechanism: read only: the operator's two doors and the checks that end a payout on another transaction ask it.
-- Without it: a payout could end while its own transaction can still land, and be paid twice.
CREATE OR REPLACE FUNCTION public.payout_can_land_no_more(p_withdrawal_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT COALESCE((
        SELECT CASE
               WHEN signed.protocol IS NULL THEN NOT EXISTS (
                   SELECT 1 FROM public.evm_nonce_allocations AS allocation
                    WHERE allocation.withdrawal_id = payout.id
                      AND allocation.status IN ('allocated', 'signed', 'broadcast', 'reconciliation_required'))
               WHEN signed.protocol = 'evm' THEN (
                   SELECT bool_and(public.evm_payout_nonce_consumed_elsewhere(
                              payout.blockchain_id, allocation.address, allocation.nonce, intent.tx_hash))
                     FROM public.signed_transaction_intents AS intent
                     JOIN public.evm_nonce_allocations AS allocation ON allocation.id = intent.evm_nonce_allocation_id
                    WHERE intent.withdrawal_id = payout.id)
               WHEN signed.protocol = 'bitcoin' THEN
                   public.bitcoin_payout_coin_spender(payout.id, payout.blockchain_id, FALSE) IS NOT NULL
                   OR public.bitcoin_payout_coin_spender(payout.id, payout.blockchain_id, TRUE) IS NOT NULL
               ELSE public.signed_sends_are_provably_absent(payout.id, payout.blockchain_id)
               END
          FROM public.withdrawals AS payout
          LEFT JOIN LATERAL (
               SELECT intent.protocol FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = payout.id
                LIMIT 1) AS signed ON TRUE
         WHERE payout.id = p_withdrawal_id), FALSE)
$$;

REVOKE ALL ON FUNCTION public.payout_can_land_no_more(p_withdrawal_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_can_land_no_more(p_withdrawal_id uuid) TO fiatless_runtime;
