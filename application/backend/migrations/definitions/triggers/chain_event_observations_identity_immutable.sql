-- Rule: a chain event observation keeps its identity and content.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_chain_event_observation_identity.
-- Without it: evidence of what a provider reported could be rewritten.
CREATE TRIGGER chain_event_observations_identity_immutable BEFORE UPDATE ON public.chain_event_observations FOR EACH ROW EXECUTE FUNCTION public.protect_chain_event_observation_identity();
COMMENT ON TRIGGER chain_event_observations_identity_immutable ON public.chain_event_observations IS
    'Rule: a chain event observation keeps its identity and content. Mechanism: re-check only: BEFORE UPDATE row '
    'trigger running protect_chain_event_observation_identity. Without it: evidence of what a provider reported '
    'could be rewritten.';
