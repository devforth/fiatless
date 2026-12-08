-- Rule: confirmation policies are immutable; create a new version.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER confirmation_policies_immutable BEFORE DELETE OR UPDATE ON public.confirmation_policies FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('confirmation policies are immutable; create a new version');
COMMENT ON TRIGGER confirmation_policies_immutable ON public.confirmation_policies IS
    'Rule: confirmation policies are immutable; create a new version. Mechanism: reject: BEFORE DELETE or UPDATE '
    'row trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and '
    'audit events, could be rewritten.';
