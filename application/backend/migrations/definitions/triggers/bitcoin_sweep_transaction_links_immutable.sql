-- Rule: Bitcoin sweep transaction links are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER bitcoin_sweep_transaction_links_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Bitcoin sweep transaction links are immutable');
COMMENT ON TRIGGER bitcoin_sweep_transaction_links_immutable ON public.bitcoin_sweep_transaction_links IS
    'Rule: Bitcoin sweep transaction links are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger '
    'running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, '
    'could be rewritten.';
