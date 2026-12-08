-- Rule: treasury binding revisions are append-only, and each follows the newest revision and the binding as it
--   stands.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running
--   guard_chain_signer_binding_revision.
-- Without it: the history of which address held the treasury could be rewritten or forked.
CREATE TRIGGER chain_signer_binding_revisions_append_only BEFORE INSERT OR DELETE OR UPDATE ON public.chain_signer_binding_revisions FOR EACH ROW EXECUTE FUNCTION public.guard_chain_signer_binding_revision();
COMMENT ON TRIGGER chain_signer_binding_revisions_append_only ON public.chain_signer_binding_revisions IS
    'Rule: treasury binding revisions are append-only, and each follows the newest revision and the binding as it '
    'stands. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running '
    'guard_chain_signer_binding_revision. Without it: the history of which address held the treasury could be '
    'rewritten or forked.';
