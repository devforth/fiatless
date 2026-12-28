-- Rule: builds the api's held_payment object from a payment's hold: what waits, where the shop sent it, and once it
--   arrived how much and in which transaction.
-- Mechanism: read only: the api's credits, its answer for a held payment and the held_payment.updated event call it.
-- Without it: the three could describe one held payment in three ways.
CREATE OR REPLACE FUNCTION public.held_payment(p_hold_id uuid) RETURNS jsonb
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT jsonb_build_object(
               'id', hold.id,
               'status', hold.status,
               'destination', CASE WHEN hold.destination_address IS NOT NULL THEN
                   jsonb_build_object('address', hold.destination_address, 'tag', hold.destination_tag) END,
               'amount_sent', trim_scale(sent.amount)::text,
               'tx_hash', sent.tx_hash,
               'reason', hold.reason)
      FROM public.payment_holds AS hold
      LEFT JOIN public.withdrawals AS sent
        ON hold.status = 'returned' AND sent.payment_hold_id = hold.id AND sent.status = 'confirmed'
     WHERE hold.id = p_hold_id
$$;

GRANT ALL ON FUNCTION public.held_payment(p_hold_id uuid) TO fiatless_runtime;
