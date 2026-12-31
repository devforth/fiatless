-- Rule: answers whether a payout may end on a transaction it did not sign: a confirmed one with a transfer left for it,
--   which took money out of the treasury and which no payout signed but a failed one or one another transaction paid.
-- Mechanism: read only: the operator's door and the checks that end a payout on another transaction ask it.
-- Without it: a payout could be confirmed on another payout's transfer, or on money that never left the treasury.
CREATE OR REPLACE FUNCTION public.payout_is_paid_by(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT COALESCE((
        SELECT payout.kind = 'payout'
               AND landed.state = 'confirmed'
               AND public.transaction_pays_payout(payout.id, landed.id)
               AND EXISTS (
                   SELECT 1
                     FROM (SELECT id FROM public.chain_events
                            WHERE chain_transaction_id = landed.id AND status = 'canonical' OFFSET 0) AS event
                    CROSS JOIN LATERAL (
                          SELECT address, amount FROM public.chain_effects WHERE event_id = event.id OFFSET 0) AS effect
                    WHERE effect.amount < 0
                      AND public.effect_address_spelling(runtime.namespace, effect.address)
                          = public.effect_address_spelling(runtime.namespace, signer.main_address))
               AND NOT EXISTS (
                   SELECT 1
                     FROM public.signed_transaction_intents AS intent
                     JOIN public.withdrawals AS own ON own.id = intent.withdrawal_id
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.tx_hash = landed.tx_hash
                      -- Nor one confirmed on another transaction that stands: this one is a second payment.
                      AND (own.id = payout.id OR own.kind <> 'payout' OR own.status <> 'failed' AND NOT EXISTS (
                           SELECT 1 FROM public.chain_transactions AS settled
                            WHERE own.status = 'confirmed' AND settled.id = own.chain_transaction_id
                              AND settled.id <> landed.id AND settled.state = 'confirmed')))
          FROM public.withdrawals AS payout
          JOIN public.chain_transactions AS landed
            ON landed.id = p_transaction_id AND landed.blockchain_id = payout.blockchain_id
          JOIN public.chain_signer_bindings AS signer ON signer.blockchain_id = payout.blockchain_id
          LEFT JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = payout.blockchain_id
         WHERE payout.id = p_withdrawal_id), FALSE)
$$;

GRANT ALL ON FUNCTION public.payout_is_paid_by(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
