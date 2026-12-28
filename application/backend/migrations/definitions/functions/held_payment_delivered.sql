-- Rule: answers how much of a held payment's send reached the address the shop named, never more than was sent; NULL
--   where nothing did. A token that takes a fee of its transfers delivers less.
-- Mechanism: read only: the api's held_payment object and the send's outcome read it.
-- Without it: the shop could hear that its customer has money the token kept.
CREATE OR REPLACE FUNCTION public.held_payment_delivered(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS numeric
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT CASE WHEN sum(credit.amount) > 0 THEN LEAST(sum(credit.amount), min(sent.amount)) END
      FROM public.withdrawals AS sent
      LEFT JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = sent.blockchain_id
     CROSS JOIN LATERAL (
           SELECT event.id FROM public.chain_events AS event
            WHERE event.chain_transaction_id = p_transaction_id AND event.status = 'canonical'
           OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT effect.amount, effect.address, effect.chain_asset_id, effect.kind
             FROM public.chain_effects AS effect WHERE effect.event_id = event.id
           OFFSET 0) AS credit
     WHERE sent.id = p_withdrawal_id AND credit.amount > 0 AND credit.kind = 'balance_delta'
       AND credit.chain_asset_id = sent.chain_asset_id
       AND credit.address = public.effect_address_spelling(runtime.namespace, sent.destination_address)
$$;

GRANT ALL ON FUNCTION public.held_payment_delivered(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
