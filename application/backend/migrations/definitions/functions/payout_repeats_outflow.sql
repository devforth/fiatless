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
         -- From the payout, each step by key alone (OFFSET 0): asked of every incident, thousands of held payouts beside
         -- as many incidents took the claim past its deadline.
         -- shortcut: reads every past credit at a shared address (35 s for 2,500 held payouts to one that took 100,000);
         -- add the amount to idx_chain_effects_asset_address when an address holds several times that.
         CROSS JOIN LATERAL (
               SELECT event_id FROM public.chain_effects
                WHERE chain_asset_id = withdrawal.chain_asset_id AND amount = withdrawal.amount
                  AND address IN (withdrawal.destination_address, lower(withdrawal.destination_address))
               OFFSET 0) AS credit
         CROSS JOIN LATERAL (
               SELECT chain_transaction_id FROM public.chain_events WHERE id = credit.event_id OFFSET 0) AS event
         CROSS JOIN LATERAL (
               SELECT chain_transaction_id FROM public.treasury_incidents
                WHERE chain_transaction_id = event.chain_transaction_id
                  AND chain_asset_id = withdrawal.chain_asset_id AND blockchain_id = withdrawal.blockchain_id
                  AND kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
                  AND NOT paid_no_payout
               OFFSET 0) AS incident
         WHERE withdrawal.id = p_withdrawal_id
           AND public.transaction_pays_payout(withdrawal.id, incident.chain_transaction_id)
           AND NOT EXISTS (
               SELECT 1 FROM public.repeated_payout_releases AS released
                WHERE released.withdrawal_id = withdrawal.id
                  AND released.chain_transaction_id = incident.chain_transaction_id))
$$;

REVOKE ALL ON FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) TO fiatless_runtime;
