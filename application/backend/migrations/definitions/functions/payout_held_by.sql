-- Rule: lists the treasury incidents whose landed transaction paid a payout, unless an operator released the payout
--   past that transaction.
-- Mechanism: read only: the console's Send anyway and the payout claims read it.
-- Without it: a payout another transfer already paid could be sent again.
CREATE OR REPLACE FUNCTION public.payout_held_by(p_withdrawal_id uuid) RETURNS TABLE(incident_id uuid, chain_transaction_id uuid, tx_hash text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT incident.id, incident.chain_transaction_id, landed.tx_hash
      FROM public.withdrawals AS withdrawal
      JOIN public.treasury_incidents AS incident
        ON incident.blockchain_id = withdrawal.blockchain_id
       AND incident.chain_asset_id = withdrawal.chain_asset_id
       AND incident.kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
       AND NOT incident.paid_no_payout
      JOIN public.chain_transactions AS landed ON landed.id = incident.chain_transaction_id
     WHERE withdrawal.id = p_withdrawal_id
       AND public.withdrawal_transfer_movement(withdrawal.id, incident.chain_transaction_id) = 'paid'
       AND NOT EXISTS (
           SELECT 1 FROM public.repeated_payout_releases AS released
            WHERE released.withdrawal_id = withdrawal.id
              AND released.chain_transaction_id = incident.chain_transaction_id)
     ORDER BY landed.tx_hash, incident.id
$$;

COMMENT ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) IS
    'Rule: lists the treasury incidents whose landed transaction paid a payout, unless an operator released the '
    'payout past that transaction. Mechanism: read only: the console''s Send anyway and the payout claims read it. '
    'Without it: a payout another transfer already paid could be sent again.';

REVOKE ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) TO fiatless_runtime;
GRANT ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) TO fiatless_admin;
