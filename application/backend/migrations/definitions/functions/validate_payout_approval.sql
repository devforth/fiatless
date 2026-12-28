-- Rule: a payout enters the queue at its create only as the install's approval lets it: under Off, or under Auto
--   queued as it is created, priced, unapproved and within every limit; any other payout enters waiting for approval.
--   Each payout is stamped with whether its destination is new to the install.
-- Mechanism: advisory lock: validate_payout_limits takes it and counts the limits again.
-- Without it: approval would be decided in the api alone, so a writer with the runtime's password could queue a
--   payout past the limits, or under Manual.
CREATE OR REPLACE FUNCTION public.validate_payout_approval() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    NEW.new_destination := NOT public.payout_destination_known(NEW.blockchain_id, NEW.destination_address,
                                                               NEW.destination_tag);
    IF NEW.status = 'needs_approval' THEN
        RETURN NEW;
    END IF;
    -- One not queued, or with a reason to wait, has no value the limits would let through.
    PERFORM public.validate_payout_limits(NEW.destination_address,
        CASE WHEN NEW.status = 'queued' AND NEW.approval_reason IS NULL THEN NEW.usd_value END,
        NEW.new_destination, NEW.created_at);
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER withdrawals_unapproved_payout_guard BEFORE INSERT ON public.withdrawals FOR EACH ROW WHEN ((new.kind = 'payout'::text)) EXECUTE FUNCTION public.validate_payout_approval();
