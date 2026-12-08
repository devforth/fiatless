-- Rule: ledger transaction visibility links are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER ledger_chain_transaction_roles_immutable BEFORE DELETE OR UPDATE ON public.ledger_chain_transaction_roles FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('ledger transaction visibility links are immutable');
COMMENT ON TRIGGER ledger_chain_transaction_roles_immutable ON public.ledger_chain_transaction_roles IS
    'Rule: ledger transaction visibility links are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row '
    'trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';
