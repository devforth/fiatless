-- Rule: signed transaction identity and bytes are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER signed_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('signed transaction identity and bytes are immutable');
COMMENT ON TRIGGER signed_transaction_intents_immutable ON public.signed_transaction_intents IS
    'Rule: signed transaction identity and bytes are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row '
    'trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';
