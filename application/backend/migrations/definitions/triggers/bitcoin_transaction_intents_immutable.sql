-- Rule: Bitcoin transaction intents are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER bitcoin_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Bitcoin transaction intents are immutable');
COMMENT ON TRIGGER bitcoin_transaction_intents_immutable ON public.bitcoin_transaction_intents IS
    'Rule: Bitcoin transaction intents are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger '
    'running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, '
    'could be rewritten.';
