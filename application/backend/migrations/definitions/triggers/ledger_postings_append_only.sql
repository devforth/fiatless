-- Rule: ledger postings are append-only.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER ledger_postings_append_only BEFORE DELETE OR UPDATE ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('ledger postings are append-only');
COMMENT ON TRIGGER ledger_postings_append_only ON public.ledger_postings IS
    'Rule: ledger postings are append-only. Mechanism: reject: BEFORE DELETE or UPDATE row trigger running '
    'reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, could be '
    'rewritten.';
