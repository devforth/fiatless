-- Rule: counts what the merchant's payouts that went out without approval hold now: one destination's USD over the
--   last 24 hours, the install's USD and payouts over the last hour and the last 24 hours, and the USD to addresses
--   that were new to it over the last 24 hours.
-- Mechanism: read only: the api's payout create and the approval guard both count the limits by it, under the
--   install's payout approval lock.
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
      FROM public.withdrawals AS payout
     WHERE payout.kind = 'payout' AND payout.approval_reason IS NULL
       AND payout.created_at > now() - interval '24 hours'
$$;

COMMENT ON FUNCTION public.payout_limit_window(p_destination_address text) IS
    'Rule: counts what the merchant''s payouts that went out without approval hold now: one destination''s USD over '
    'the last 24 hours, the install''s USD and payouts over the last hour and the last 24 hours, and the USD to '
    'addresses that were new to it over the last 24 hours. Mechanism: read only: the api''s payout create and the '
    'approval guard both count the limits by it, under the install''s payout approval lock. Without it: the database '
    'could not count the limits again, or would count them unlike the api.';

REVOKE ALL ON FUNCTION public.payout_limit_window(p_destination_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_limit_window(p_destination_address text) TO fiatless_runtime;
