-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, namespace row trigger, when (((old.blockchain_id IS
--   DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))), running
--   recount_treasury_of_changed_network.
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE TRIGGER chain_runtime_identities_recount_moved_treasury AFTER UPDATE OF blockchain_id, namespace ON public.chain_runtime_identities FOR EACH ROW WHEN (((old.blockchain_id IS DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))) EXECUTE FUNCTION public.recount_treasury_of_changed_network();
COMMENT ON TRIGGER chain_runtime_identities_recount_moved_treasury ON public.chain_runtime_identities IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total: AFTER UPDATE OF blockchain_id, namespace row trigger, when (((old.blockchain_id IS '
    'DISTINCT FROM new.blockchain_id) OR ((old.namespace)::text IS DISTINCT FROM (new.namespace)::text))), running '
    'recount_treasury_of_changed_network. Without it: the treasury''s posted balance would follow the old treasury '
    'address.';
