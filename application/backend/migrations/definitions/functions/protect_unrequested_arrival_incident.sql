-- Rule: an unrequested arrival incident is decided once.
-- Mechanism: re-check only, before the update.
-- Without it: an arrival could be accepted after it was dismissed, or the reverse.
CREATE OR REPLACE FUNCTION public.protect_unrequested_arrival_incident() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF OLD.status <> 'open' THEN
        RAISE EXCEPTION 'unrequested arrival incident % is already %', OLD.id, OLD.status
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_unrequested_arrival_incident() IS
    'Rule: an unrequested arrival incident is decided once. Mechanism: re-check only, before the update. Without '
    'it: an arrival could be accepted after it was dismissed, or the reverse.';

REVOKE ALL ON FUNCTION public.protect_unrequested_arrival_incident() FROM PUBLIC;

-- Rule: an unrequested arrival incident is decided once.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_unrequested_arrival_incident.
-- Without it: an arrival could be accepted after it was dismissed, or the reverse.
CREATE OR REPLACE TRIGGER unrequested_arrival_incidents_guard BEFORE UPDATE ON public.unrequested_arrival_incidents FOR EACH ROW EXECUTE FUNCTION public.protect_unrequested_arrival_incident();
COMMENT ON TRIGGER unrequested_arrival_incidents_guard ON public.unrequested_arrival_incidents IS
    'Rule: an unrequested arrival incident is decided once. Mechanism: re-check only: BEFORE UPDATE row trigger '
    'running protect_unrequested_arrival_incident. Without it: an arrival could be accepted after it was dismissed,'
    ' or the reverse.';
