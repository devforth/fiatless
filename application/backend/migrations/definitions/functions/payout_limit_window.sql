-- Rule: counts what the merchant's payouts that went out without approval hold now, held payments the shop sent to an
--   address among them: one destination's USD over the last 24 hours, the install's USD and payouts over the last hour
--   and the last 24 hours, and the USD to addresses that were new to it over the last 24 hours.
-- Mechanism: read only: the api's payout create, its answer for a held payment and validate_payout_limits all count the
--   limits by it, under the install's payout approval lock.
-- Without it: the database could not count the limits again, or would count them unlike the api.
CREATE OR REPLACE FUNCTION public.payout_limit_window(p_destination_address text) RETURNS TABLE(destination_24h_usd numeric, install_hour_usd numeric, install_day_usd numeric, install_hour_payouts bigint, install_day_payouts bigint, new_destinations_24h_usd numeric)
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    -- now() is the create's own start, a bound idx_withdrawals_payouts_without_approval ranges over. The day is the
    -- last 24 hours, never a calendar day, so no midnight opens a second one.
    SELECT COALESCE(sum(payout.usd_value) FILTER (WHERE payout.destination_address = p_destination_address), 0),
           COALESCE(sum(payout.usd_value) FILTER (WHERE payout.created_at > now() - interval '1 hour'), 0),
           COALESCE(sum(payout.usd_value), 0),
           count(*) FILTER (WHERE payout.created_at > now() - interval '1 hour'),
           count(*),
           COALESCE(sum(payout.usd_value) FILTER (WHERE payout.new_destination), 0)
      FROM (SELECT paid.usd_value, paid.destination_address, paid.new_destination, paid.created_at
              FROM public.withdrawals AS paid
             WHERE paid.kind = 'payout' AND paid.approval_reason IS NULL
               AND paid.created_at > now() - interval '24 hours'
            UNION ALL
            -- By its answer, and only while it is on its way or paid: one that asks again sent nothing.
            SELECT hold.usd_value, hold.destination_address, hold.new_destination, hold.answered_at
              FROM public.payment_holds AS hold
             WHERE hold.destination_address IS NOT NULL AND hold.status IN ('sending', 'returned')
               AND hold.approved_by IS NULL AND hold.answered_at > now() - interval '24 hours') AS payout
$$;

GRANT ALL ON FUNCTION public.payout_limit_window(p_destination_address text) TO fiatless_runtime;
