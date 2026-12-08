-- Rule: answers whether a payout's transaction delivered it: its paired transfer effects, a shortfall beside its
--   incident, or an operator's ruling.
-- Mechanism: read only: a helper the principal posting check calls.
-- Without it: a payout could settle on a transfer that did not pay its destination.
CREATE OR REPLACE FUNCTION public.withdrawal_transfer_delivered(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT CASE movement.kind
           WHEN 'paid' THEN TRUE
           WHEN 'short' THEN COALESCE(movement.ruled, EXISTS (
                SELECT 1
                  FROM public.withdrawals AS withdrawal
                  JOIN public.treasury_incidents AS incident
                    ON incident.chain_transaction_id = p_transaction_id
                   AND incident.blockchain_id = withdrawal.blockchain_id
                   AND incident.chain_asset_id = withdrawal.chain_asset_id
                   AND incident.kind = 'transfer_shortfall'
                 WHERE withdrawal.id = p_withdrawal_id
                   AND incident.amount = public.withdrawal_transfer_shortfall(p_withdrawal_id, p_transaction_id)))
           WHEN 'unclear' THEN COALESCE(movement.ruled, FALSE)
           ELSE FALSE
           END
      FROM (SELECT public.withdrawal_transfer_movement(p_withdrawal_id, p_transaction_id) AS kind,
                   (SELECT ruling.outcome = 'delivered'
                      FROM public.withdrawal_settlement_rulings AS ruling
                     WHERE ruling.withdrawal_id = p_withdrawal_id
                       AND ruling.chain_transaction_id = p_transaction_id) AS ruled) AS movement
$$;

COMMENT ON FUNCTION public.withdrawal_transfer_delivered(p_withdrawal_id uuid, p_transaction_id uuid) IS
    'Rule: answers whether a payout''s transaction delivered it: its paired transfer effects, a shortfall beside '
    'its incident, or an operator''s ruling. Mechanism: read only: a helper the principal posting check calls. '
    'Without it: a payout could settle on a transfer that did not pay its destination.';

REVOKE ALL ON FUNCTION public.withdrawal_transfer_delivered(p_withdrawal_id uuid, p_transaction_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.withdrawal_transfer_delivered(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
