-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total: AFTER INSERT or DELETE row trigger running recount_treasury_of_changed_network.
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE TRIGGER chain_runtime_identities_recount_treasury AFTER INSERT OR DELETE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.recount_treasury_of_changed_network();
COMMENT ON TRIGGER chain_runtime_identities_recount_treasury ON public.chain_runtime_identities IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total: AFTER INSERT or DELETE row trigger running recount_treasury_of_changed_network. Without'
    ' it: the treasury''s posted balance would follow the old treasury address.';
