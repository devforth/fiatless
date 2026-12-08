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
