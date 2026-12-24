-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total, per row. It runs with JIT off (definitions/README.md, Planner settings).
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE OR REPLACE FUNCTION public.recount_treasury_of_changed_network() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        PERFORM public.recount_treasury_posted_balances(OLD.blockchain_id);
    END IF;
    IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id) THEN
        PERFORM public.recount_treasury_posted_balances(NEW.blockchain_id);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_treasury_of_changed_network() IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total, per row. It runs with JIT off (definitions/README.md, Planner settings). Without it: '
    'the treasury''s posted balance would follow the old treasury address.';

REVOKE ALL ON FUNCTION public.recount_treasury_of_changed_network() FROM PUBLIC;

-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, namespace row trigger, when (((old.blockchain_id IS
--   DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))), running
--   recount_treasury_of_changed_network.
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE OR REPLACE TRIGGER chain_runtime_identities_recount_moved_treasury AFTER UPDATE OF blockchain_id, namespace ON public.chain_runtime_identities FOR EACH ROW WHEN (((old.blockchain_id IS DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))) EXECUTE FUNCTION public.recount_treasury_of_changed_network();
COMMENT ON TRIGGER chain_runtime_identities_recount_moved_treasury ON public.chain_runtime_identities IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total: AFTER UPDATE OF blockchain_id, namespace row trigger, when (((old.blockchain_id IS '
    'DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))), running '
    'recount_treasury_of_changed_network. Without it: the treasury''s posted balance would follow the old treasury '
    'address.';

-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total: AFTER INSERT or DELETE row trigger running recount_treasury_of_changed_network.
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE OR REPLACE TRIGGER chain_runtime_identities_recount_treasury AFTER INSERT OR DELETE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.recount_treasury_of_changed_network();
COMMENT ON TRIGGER chain_runtime_identities_recount_treasury ON public.chain_runtime_identities IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total: AFTER INSERT or DELETE row trigger running recount_treasury_of_changed_network. Without'
    ' it: the treasury''s posted balance would follow the old treasury address.';

-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total: AFTER UPDATE OF main_address row trigger, when (((old.main_address)::text IS DISTINCT FROM
--   (new.main_address)::text)), running recount_treasury_of_changed_network.
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE OR REPLACE TRIGGER chain_signer_bindings_recount_moved_treasury AFTER UPDATE OF main_address ON public.chain_signer_bindings FOR EACH ROW WHEN (((old.main_address)::text IS DISTINCT FROM (new.main_address)::text)) EXECUTE FUNCTION public.recount_treasury_of_changed_network();
COMMENT ON TRIGGER chain_signer_bindings_recount_moved_treasury ON public.chain_signer_bindings IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total: AFTER UPDATE OF main_address row trigger, when (((old.main_address)::text IS DISTINCT '
    'FROM (new.main_address)::text)), running recount_treasury_of_changed_network. Without it: the treasury''s '
    'posted balance would follow the old treasury address.';

-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total: AFTER INSERT or DELETE row trigger running recount_treasury_of_changed_network.
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE OR REPLACE TRIGGER chain_signer_bindings_recount_treasury AFTER INSERT OR DELETE ON public.chain_signer_bindings FOR EACH ROW EXECUTE FUNCTION public.recount_treasury_of_changed_network();
COMMENT ON TRIGGER chain_signer_bindings_recount_treasury ON public.chain_signer_bindings IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total: AFTER INSERT or DELETE row trigger running recount_treasury_of_changed_network. Without'
    ' it: the treasury''s posted balance would follow the old treasury address.';
