-- Rule: a signed intent is written only by the payout's live signing claim, and an EVM one with its live nonce
--   allocation's nonce and source address.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_signed_transaction_intent.
-- Without it: a worker that lost its lease could sign, or an EVM payout sign with a nonce it does not hold.
CREATE TRIGGER signed_transaction_intents_insert_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_signed_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_insert_guard ON public.signed_transaction_intents IS
    'Rule: a signed intent is written only by the payout''s live signing claim, and an EVM one with its live nonce '
    'allocation''s nonce and source address. Mechanism: row lock: BEFORE INSERT row trigger running '
    'validate_signed_transaction_intent. Without it: a worker that lost its lease could sign, or an EVM payout sign'
    ' with a nonce it does not hold.';
