-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total: AFTER UPDATE OF main_address row trigger, when (((old.main_address)::text IS DISTINCT FROM
--   (new.main_address)::text)), running recount_treasury_of_changed_network.
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE TRIGGER chain_signer_bindings_recount_moved_treasury AFTER UPDATE OF main_address ON public.chain_signer_bindings FOR EACH ROW WHEN (((old.main_address)::text IS DISTINCT FROM (new.main_address)::text)) EXECUTE FUNCTION public.recount_treasury_of_changed_network();
COMMENT ON TRIGGER chain_signer_bindings_recount_moved_treasury ON public.chain_signer_bindings IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total: AFTER UPDATE OF main_address row trigger, when (((old.main_address)::text IS DISTINCT '
    'FROM (new.main_address)::text)), running recount_treasury_of_changed_network. Without it: the treasury''s '
    'posted balance would follow the old treasury address.';
