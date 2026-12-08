-- Rule: outbound canonical reorg ownership links are append-only.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER outbound_canonical_reorg_account_fences_append_only BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('outbound canonical reorg ownership links are append-only');
COMMENT ON TRIGGER outbound_canonical_reorg_account_fences_append_only ON public.outbound_canonical_reorg_account_fences IS
    'Rule: outbound canonical reorg ownership links are append-only. Mechanism: reject: BEFORE DELETE or UPDATE row'
    ' trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';
