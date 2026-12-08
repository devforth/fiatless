-- Rule: answers whether a treasury incident's landed transaction already paid this payout and no operator released
--   it past that transaction.
-- Mechanism: read only: a helper the payout claim calls.
-- Without it: a payout another transfer already paid could be sent again.
CREATE OR REPLACE FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.withdrawals AS withdrawal
          JOIN public.treasury_incidents AS incident
            ON incident.blockchain_id = withdrawal.blockchain_id
           AND incident.chain_asset_id = withdrawal.chain_asset_id
           AND incident.kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
           AND NOT incident.paid_no_payout
         WHERE withdrawal.id = p_withdrawal_id
           AND public.withdrawal_transfer_movement(withdrawal.id, incident.chain_transaction_id) = 'paid'
           AND NOT EXISTS (
               SELECT 1 FROM public.repeated_payout_releases AS released
                WHERE released.withdrawal_id = withdrawal.id
                  AND released.chain_transaction_id = incident.chain_transaction_id))
$$;

COMMENT ON FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) IS
    'Rule: answers whether a treasury incident''s landed transaction already paid this payout and no operator '
    'released it past that transaction. Mechanism: read only: a helper the payout claim calls. Without it: a payout'
    ' another transfer already paid could be sent again.';

REVOKE ALL ON FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) TO fiatless_runtime;
