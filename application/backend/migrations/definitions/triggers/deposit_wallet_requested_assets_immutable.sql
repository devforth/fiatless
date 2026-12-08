-- Rule: requested deposit assets are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER deposit_wallet_requested_assets_immutable BEFORE DELETE OR UPDATE ON public.deposit_wallet_requested_assets FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('requested deposit assets are immutable');
COMMENT ON TRIGGER deposit_wallet_requested_assets_immutable ON public.deposit_wallet_requested_assets IS
    'Rule: requested deposit assets are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger running '
    'reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, could be '
    'rewritten.';
