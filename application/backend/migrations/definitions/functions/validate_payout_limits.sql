-- Rule: what goes out without a person's approval goes out only as the install's approval lets it: under Off, or under
--   Auto priced, counted from now and within every limit.
-- Mechanism: advisory lock: under Auto it takes the install's payout approval lock, which the api's create and its answer
--   for a held payment hold from their own count to their commit, and counts the limits again by payout_limit_window, as
--   the api counts them.
-- Without it: a payout and a held payment sent to an address would each keep a copy of the limits, and one could pass
--   what the other holds.
CREATE OR REPLACE FUNCTION public.validate_payout_limits(p_destination_address text, p_usd_value numeric, p_new_destination boolean, p_at timestamptz) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    settings public.payout_approval_settings;
    held record;
BEGIN
    SELECT * INTO STRICT settings FROM public.payout_approval_settings;
    IF settings.mode = 'off' THEN
        RETURN;
    END IF;
    -- One dated before now() would count in no window the next payout reads.
    IF settings.mode <> 'auto' OR p_usd_value IS NULL OR p_at IS NULL OR p_at < now() THEN
        RAISE EXCEPTION 'under % this payout waits for approval: it enters the queue only priced and unapproved, as it is created', settings.mode
            USING ERRCODE = '23514', CONSTRAINT = 'payout_waits_for_approval';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('fiatless:payout-approval', 0));
    -- In a statement after the lock, so it sees what the last holder committed.
    SELECT * INTO STRICT held FROM public.payout_limit_window(p_destination_address);
    IF held.destination_24h_usd + p_usd_value > settings.destination_24h_usd OR
       held.install_hour_usd + p_usd_value > settings.install_hour_usd OR
       held.install_day_usd + p_usd_value > settings.install_day_usd OR
       held.install_hour_payouts + 1 > settings.install_hour_payouts OR
       held.install_day_payouts + 1 > settings.install_day_payouts OR
       (p_new_destination AND held.new_destinations_24h_usd + p_usd_value > settings.new_destinations_24h_usd) THEN
        RAISE EXCEPTION 'a payout of % USD passes a payout approval limit: it waits for approval', p_usd_value
            USING ERRCODE = '23514', CONSTRAINT = 'payout_within_the_approval_limits';
    END IF;
END;
$$;

GRANT ALL ON FUNCTION public.validate_payout_limits(p_destination_address text, p_usd_value numeric, p_new_destination boolean, p_at timestamptz) TO fiatless_runtime;
