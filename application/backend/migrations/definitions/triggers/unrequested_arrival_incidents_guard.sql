-- Rule: an unrequested arrival incident is decided once.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_unrequested_arrival_incident.
-- Without it: an arrival could be accepted after it was dismissed, or the reverse.
CREATE TRIGGER unrequested_arrival_incidents_guard BEFORE UPDATE ON public.unrequested_arrival_incidents FOR EACH ROW EXECUTE FUNCTION public.protect_unrequested_arrival_incident();
COMMENT ON TRIGGER unrequested_arrival_incidents_guard ON public.unrequested_arrival_incidents IS
    'Rule: an unrequested arrival incident is decided once. Mechanism: re-check only: BEFORE UPDATE row trigger '
    'running protect_unrequested_arrival_incident. Without it: an arrival could be accepted after it was dismissed,'
    ' or the reverse.';
