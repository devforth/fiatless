-- Rule: an XRPL payout intent signs its payout's exact asset and amount, refuses by name a trust line or reserve
--   that cannot carry it, and is signed again only at the same sequence or once an earlier one's window closed and
--   it did not land.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'xrpl'::text)), running
--   validate_new_xrpl_transaction_intent.
-- Without it: a payout could be paid twice, or in an issuer's currency nobody owes the customer.
CREATE TRIGGER signed_transaction_intents_xrpl_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'xrpl'::text)) EXECUTE FUNCTION public.validate_new_xrpl_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_xrpl_guard ON public.signed_transaction_intents IS
    'Rule: an XRPL payout intent signs its payout''s exact asset and amount, refuses by name a trust line or '
    'reserve that cannot carry it, and is signed again only at the same sequence or once an earlier one''s window '
    'closed and it did not land. Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text ='
    ' ''xrpl''::text)), running validate_new_xrpl_transaction_intent. Without it: a payout could be paid twice, or '
    'in an issuer''s currency nobody owes the customer.';
