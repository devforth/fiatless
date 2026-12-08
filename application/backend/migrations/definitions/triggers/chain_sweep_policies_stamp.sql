-- Rule: a sweep policy's update time is the database's clock.
-- Mechanism: stamp: BEFORE INSERT or UPDATE row trigger running stamp_chain_sweep_policy_change.
-- Without it: a policy change could carry a writer's skewed time.
CREATE TRIGGER chain_sweep_policies_stamp BEFORE INSERT OR UPDATE ON public.chain_sweep_policies FOR EACH ROW EXECUTE FUNCTION public.stamp_chain_sweep_policy_change();
COMMENT ON TRIGGER chain_sweep_policies_stamp ON public.chain_sweep_policies IS
    'Rule: a sweep policy''s update time is the database''s clock. Mechanism: stamp: BEFORE INSERT or UPDATE row '
    'trigger running stamp_chain_sweep_policy_change. Without it: a policy change could carry a writer''s skewed '
    'time.';
