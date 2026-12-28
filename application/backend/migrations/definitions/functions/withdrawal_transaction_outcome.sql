-- Rule: answers whether a payout's transaction paid it: TRUE paid, FALSE failed or moved nothing, a ruling for a
--   short or unclear transfer, NULL unknown. A held payment's send paid where any of it reached its address.
-- Mechanism: read only: a helper the fee posting and lifecycle checks call.
-- Without it: a Tron success that moved nothing could settle as a paid payout.
CREATE OR REPLACE FUNCTION public.withdrawal_transaction_outcome(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT CASE
           WHEN movement.kind IS NULL THEN NULL
           WHEN movement.kind IN ('failed', 'nothing') THEN FALSE
           WHEN movement.kind = 'paid' THEN TRUE
           ELSE COALESCE((
                SELECT ruling.outcome = 'delivered'
                  FROM public.withdrawal_settlement_rulings AS ruling
                 WHERE ruling.withdrawal_id = p_withdrawal_id
                   AND ruling.chain_transaction_id = p_transaction_id), (
                SELECT sent.payment_hold_id IS NULL
                       OR public.held_payment_delivered(sent.id, p_transaction_id) IS NOT NULL
                  FROM public.withdrawals AS sent
                 WHERE sent.id = p_withdrawal_id))
           END
      FROM (SELECT public.withdrawal_transfer_movement(p_withdrawal_id, p_transaction_id) AS kind) AS movement
$$;

GRANT ALL ON FUNCTION public.withdrawal_transaction_outcome(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
