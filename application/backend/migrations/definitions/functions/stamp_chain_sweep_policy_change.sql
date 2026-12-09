-- Rule: a sweep policy's update time is the database's clock.
-- Mechanism: stamp: writes updated_at before the insert or update.
-- Without it: a policy change could carry a writer's skewed time.
CREATE OR REPLACE FUNCTION public.stamp_chain_sweep_policy_change() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    NEW.updated_at := clock_timestamp();
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.stamp_chain_sweep_policy_change() IS
    'Rule: a sweep policy''s update time is the database''s clock. Mechanism: stamp: writes updated_at before the '
    'insert or update. Without it: a policy change could carry a writer''s skewed time.';

REVOKE ALL ON FUNCTION public.stamp_chain_sweep_policy_change() FROM PUBLIC;

-- Rule: a sweep policy's update time is the database's clock.
-- Mechanism: stamp: BEFORE INSERT or UPDATE row trigger running stamp_chain_sweep_policy_change.
-- Without it: a policy change could carry a writer's skewed time.
CREATE OR REPLACE TRIGGER chain_sweep_policies_stamp BEFORE INSERT OR UPDATE ON public.chain_sweep_policies FOR EACH ROW EXECUTE FUNCTION public.stamp_chain_sweep_policy_change();
COMMENT ON TRIGGER chain_sweep_policies_stamp ON public.chain_sweep_policies IS
    'Rule: a sweep policy''s update time is the database''s clock. Mechanism: stamp: BEFORE INSERT or UPDATE row '
    'trigger running stamp_chain_sweep_policy_change. Without it: a policy change could carry a writer''s skewed '
    'time.';
