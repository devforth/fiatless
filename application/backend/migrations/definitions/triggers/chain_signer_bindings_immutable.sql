-- Rule: a treasury binding never changes or goes, except by the audited re-bind.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_chain_signer_binding_mutation.
-- Without it: the treasury address could move without its revision and checks.
CREATE TRIGGER chain_signer_bindings_immutable BEFORE DELETE OR UPDATE ON public.chain_signer_bindings FOR EACH ROW EXECUTE FUNCTION public.reject_chain_signer_binding_mutation();
COMMENT ON TRIGGER chain_signer_bindings_immutable ON public.chain_signer_bindings IS
    'Rule: a treasury binding never changes or goes, except by the audited re-bind. Mechanism: reject: BEFORE '
    'DELETE or UPDATE row trigger running reject_chain_signer_binding_mutation. Without it: the treasury address '
    'could move without its revision and checks.';
