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
      LEFT JOIN LATERAL (
           -- A reorg may have taken what arrived since: then what was sent.
           (SELECT COALESCE(public.held_payment_delivered(withdrawal.id, withdrawal.chain_transaction_id),
                            withdrawal.amount) AS amount, withdrawal.tx_hash
              FROM public.withdrawals AS withdrawal
             WHERE withdrawal.payment_hold_id = hold.id AND withdrawal.status = 'confirmed')
           UNION ALL
           -- On Bitcoin the run's version that is on the chain, or the last that was.
           (SELECT version.treasury_sat * 0.00000001, version.txid
              FROM public.bitcoin_sweep_runs AS run
              JOIN public.bitcoin_sweep_intents AS version ON version.run_id = run.id
              JOIN public.chain_transactions AS landed
                ON landed.blockchain_id = version.blockchain_id AND landed.tx_hash = version.txid
             WHERE run.payment_hold_id = hold.id AND run.status = 'confirmed'
             ORDER BY landed.state = 'reverted', version.created_at DESC
             LIMIT 1)) AS sent ON hold.status = 'returned'
     WHERE hold.id = p_hold_id
$$;

GRANT ALL ON FUNCTION public.held_payment(p_hold_id uuid) TO fiatless_runtime;
