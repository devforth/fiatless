-- Rule: asset allowlist revisions are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER asset_allowlist_revisions_immutable BEFORE DELETE OR UPDATE ON public.asset_allowlist_revisions FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('asset allowlist revisions are immutable');
COMMENT ON TRIGGER asset_allowlist_revisions_immutable ON public.asset_allowlist_revisions IS
    'Rule: asset allowlist revisions are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger running '
    'reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, could be '
    'rewritten.';
