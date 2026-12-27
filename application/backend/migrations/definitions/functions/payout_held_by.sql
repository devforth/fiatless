-- Rule: lists the treasury incidents whose transaction still has a transfer for a payout, unless an operator released
--   the payout past that transaction.
-- Mechanism: read only: the console's Send anyway and the payout claims read it.
-- Without it: a payout another transfer already paid could be sent again.
CREATE OR REPLACE FUNCTION public.payout_held_by(p_withdrawal_id uuid) RETURNS TABLE(incident_id uuid, chain_transaction_id uuid, tx_hash text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    -- DISTINCT: a transaction may pay the destination its amount twice.
    SELECT DISTINCT incident.id, incident.chain_transaction_id, landed.tx_hash
      FROM public.withdrawals AS withdrawal
     -- As payout_repeats_outflow reads them.
     CROSS JOIN LATERAL (
           SELECT event_id FROM public.chain_effects
            WHERE chain_asset_id = withdrawal.chain_asset_id AND amount = withdrawal.amount
              AND address IN (withdrawal.destination_address, lower(withdrawal.destination_address))
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT chain_transaction_id FROM public.chain_events WHERE id = credit.event_id OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT id, chain_transaction_id FROM public.treasury_incidents
            WHERE chain_transaction_id = event.chain_transaction_id
              AND chain_asset_id = withdrawal.chain_asset_id AND blockchain_id = withdrawal.blockchain_id
              AND kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
              AND NOT paid_no_payout
           OFFSET 0) AS incident
      JOIN public.chain_transactions AS landed ON landed.id = incident.chain_transaction_id
     WHERE withdrawal.id = p_withdrawal_id
       AND public.transaction_pays_payout(withdrawal.id, incident.chain_transaction_id)
       AND NOT EXISTS (
           SELECT 1 FROM public.repeated_payout_releases AS released
            WHERE released.withdrawal_id = withdrawal.id
              AND released.chain_transaction_id = incident.chain_transaction_id)
     ORDER BY landed.tx_hash, incident.id
$$;

REVOKE ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) TO fiatless_runtime;
GRANT ALL ON FUNCTION public.payout_held_by(p_withdrawal_id uuid) TO fiatless_admin;
