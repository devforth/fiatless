-- Rule: EVM fee policies are immutable; write the next revision.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER evm_fee_policies_immutable BEFORE DELETE OR UPDATE ON public.evm_fee_policies FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM fee policies are immutable; write the next revision');
COMMENT ON TRIGGER evm_fee_policies_immutable ON public.evm_fee_policies IS
    'Rule: EVM fee policies are immutable; write the next revision. Mechanism: reject: BEFORE DELETE or UPDATE row '
    'trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';
