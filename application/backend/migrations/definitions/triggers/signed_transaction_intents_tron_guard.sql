-- Rule: a Tron payout intent expires within a day, names its asset's own contract or none, and is signed again only
--   once every earlier send is expired, not in flight and not on chain.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'tron'::text)), running
--   validate_new_tron_transaction_intent.
-- Without it: a payout could be paid twice by two signed transactions inside one inclusion window.
CREATE TRIGGER signed_transaction_intents_tron_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'tron'::text)) EXECUTE FUNCTION public.validate_new_tron_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_tron_guard ON public.signed_transaction_intents IS
    'Rule: a Tron payout intent expires within a day, names its asset''s own contract or none, and is signed again '
    'only once every earlier send is expired, not in flight and not on chain. Mechanism: re-check only: BEFORE '
    'INSERT row trigger, when (((new.protocol)::text = ''tron''::text)), running '
    'validate_new_tron_transaction_intent. Without it: a payout could be paid twice by two signed transactions '
    'inside one inclusion window.';
