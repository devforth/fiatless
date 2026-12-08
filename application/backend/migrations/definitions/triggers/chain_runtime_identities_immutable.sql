-- Rule: chain runtime identities are immutable; insert an explicit binding before activation.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER chain_runtime_identities_immutable BEFORE DELETE OR UPDATE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('chain runtime identities are immutable; insert an explicit binding before activation');
COMMENT ON TRIGGER chain_runtime_identities_immutable ON public.chain_runtime_identities IS
    'Rule: chain runtime identities are immutable; insert an explicit binding before activation. Mechanism: reject:'
    ' BEFORE DELETE or UPDATE row trigger running reject_mutation. Without it: evidence the gateway keeps, such as '
    'postings, intents and audit events, could be rewritten.';
