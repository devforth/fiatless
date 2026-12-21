-- Rule: a payout enters the queue at its create only as the install's approval lets it: under Off, or under Auto
--   queued as it is created, priced, unapproved and within every limit; any other payout enters waiting for approval.
--   Each payout is stamped with whether its destination is new to the install.
-- Mechanism: advisory lock: under Auto it takes the install's payout approval lock, which the api's create holds from
--   its own count to its commit, and counts the limits again by payout_limit_window, as the api counts them.
-- Without it: approval would be decided in the api alone, so a writer with the runtime's password could queue a
--   payout past the limits, or under Manual.
CREATE OR REPLACE FUNCTION public.validate_payout_approval() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    settings public.payout_approval_settings;
    held record;
BEGIN
    NEW.new_destination := NOT public.payout_destination_known(NEW.blockchain_id, NEW.destination_address,
                                                               NEW.destination_tag);
    IF NEW.status = 'needs_approval' THEN
        RETURN NEW;
    END IF;
    SELECT * INTO STRICT settings FROM public.payout_approval_settings;
    IF settings.mode = 'off' THEN
        RETURN NEW;
    END IF;
    -- A payout created before now() would count in no window the next payout reads.
    IF settings.mode <> 'auto' OR NEW.status <> 'queued' OR NEW.usd_value IS NULL OR
       NEW.approval_reason IS NOT NULL OR NEW.created_at < now() THEN
        RAISE EXCEPTION 'under % this payout waits for approval: it enters the queue only priced and unapproved, as it is created', settings.mode
            USING ERRCODE = '23514', CONSTRAINT = 'payout_waits_for_approval';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('fiatless:payout-approval', 0));
    SELECT * INTO STRICT held FROM public.payout_limit_window(NEW.destination_address);
    IF held.destination_24h_usd + NEW.usd_value > settings.destination_24h_usd OR
       held.install_hour_usd + NEW.usd_value > settings.install_hour_usd OR
       held.install_day_usd + NEW.usd_value > settings.install_day_usd OR
       held.install_hour_payouts + 1 > settings.install_hour_payouts OR
       held.install_day_payouts + 1 > settings.install_day_payouts OR
       (NEW.new_destination AND held.new_destinations_24h_usd + NEW.usd_value > settings.new_destinations_24h_usd) THEN
        RAISE EXCEPTION 'a payout of % USD passes a payout approval limit: it waits for approval', NEW.usd_value
            USING ERRCODE = '23514', CONSTRAINT = 'payout_within_the_approval_limits';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_payout_approval() IS
    'Rule: a payout enters the queue at its create only as the install''s approval lets it: under Off, or under Auto '
    'queued as it is created, priced, unapproved and within every limit; any other payout enters waiting for '
    'approval. Each payout is stamped with whether its destination is new to the install. Mechanism: advisory lock: '
    'under Auto it takes the install''s payout approval lock, which the api''s create holds from its own count to its '
    'commit, and counts the limits again by payout_limit_window, as the api counts them. Without it: approval would '
    'be decided in the api alone, so a writer with the runtime''s password could queue a payout past the limits, or '
    'under Manual.';

REVOKE ALL ON FUNCTION public.validate_payout_approval() FROM PUBLIC;

-- Rule: a payout enters the queue at its create only as the install's approval lets it: under Off, or under Auto
--   queued as it is created, priced, unapproved and within every limit; any other payout enters waiting for approval.
--   Each payout is stamped with whether its destination is new to the install.
-- Mechanism: advisory lock: BEFORE INSERT row trigger, when ((new.kind = 'payout'::text)), running
--   validate_payout_approval.
-- Without it: approval would be decided in the api alone, so a writer with the runtime's password could queue a
--   payout past the limits, or under Manual.
CREATE OR REPLACE TRIGGER withdrawals_unapproved_payout_guard BEFORE INSERT ON public.withdrawals FOR EACH ROW WHEN ((new.kind = 'payout'::text)) EXECUTE FUNCTION public.validate_payout_approval();
COMMENT ON TRIGGER withdrawals_unapproved_payout_guard ON public.withdrawals IS
    'Rule: a payout enters the queue at its create only as the install''s approval lets it: under Off, or under Auto '
    'queued as it is created, priced, unapproved and within every limit; any other payout enters waiting for '
    'approval. Each payout is stamped with whether its destination is new to the install. Mechanism: advisory lock: '
    'BEFORE INSERT row trigger, when ((new.kind = ''payout''::text)), running validate_payout_approval. Without it: '
    'approval would be decided in the api alone, so a writer with the runtime''s password could queue a payout past '
    'the limits, or under Manual.';
