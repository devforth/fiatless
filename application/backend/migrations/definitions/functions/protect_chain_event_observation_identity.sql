-- Rule: a chain event observation keeps its identity and content.
-- Mechanism: re-check only, before the update.
-- Without it: evidence of what a provider reported could be rewritten.
CREATE OR REPLACE FUNCTION public.protect_chain_event_observation_identity() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_event_id IS DISTINCT FROM OLD.chain_event_id OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.observation_key IS DISTINCT FROM OLD.observation_key OR
       NEW.block_position IS DISTINCT FROM OLD.block_position OR
       NEW.block_hash IS DISTINCT FROM OLD.block_hash OR
       NEW.content_hash IS DISTINCT FROM OLD.content_hash OR
       NEW.first_observed_at IS DISTINCT FROM OLD.first_observed_at THEN
        RAISE EXCEPTION 'chain event observation identity/content is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_chain_event_observation_identity() IS
    'Rule: a chain event observation keeps its identity and content. Mechanism: re-check only, before the update. '
    'Without it: evidence of what a provider reported could be rewritten.';

REVOKE ALL ON FUNCTION public.protect_chain_event_observation_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_chain_event_observation_identity() TO fiatless_runtime;

-- Rule: a chain event observation keeps its identity and content.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_chain_event_observation_identity.
-- Without it: evidence of what a provider reported could be rewritten.
CREATE OR REPLACE TRIGGER chain_event_observations_identity_immutable BEFORE UPDATE ON public.chain_event_observations FOR EACH ROW EXECUTE FUNCTION public.protect_chain_event_observation_identity();
COMMENT ON TRIGGER chain_event_observations_identity_immutable ON public.chain_event_observations IS
    'Rule: a chain event observation keeps its identity and content. Mechanism: re-check only: BEFORE UPDATE row '
    'trigger running protect_chain_event_observation_identity. Without it: evidence of what a provider reported '
    'could be rewritten.';
