-- Rule: a treasury incident is never deleted and changes only by being acknowledged, once.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_treasury_incident_acknowledgement.
-- Without it: evidence of money that moved outside the gateway could be erased.
CREATE TRIGGER treasury_incidents_acknowledgement_guard BEFORE DELETE OR UPDATE ON public.treasury_incidents FOR EACH ROW EXECUTE FUNCTION public.protect_treasury_incident_acknowledgement();
COMMENT ON TRIGGER treasury_incidents_acknowledgement_guard ON public.treasury_incidents IS
    'Rule: a treasury incident is never deleted and changes only by being acknowledged, once. Mechanism: re-check '
    'only: BEFORE DELETE or UPDATE row trigger running protect_treasury_incident_acknowledgement. Without it: '
    'evidence of money that moved outside the gateway could be erased.';
