-- Rule: a Solana payout intent carries its asset's shape and mint, has the treasury pay its fee, and is signed
--   again only once the earlier blockhash expired past the scanner's rewind and the earlier send is not on chain.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'solana'::text)), running
--   validate_new_solana_transaction_intent.
-- Without it: a payout could be paid twice: Solana has no nonce, so two signings are two includable transactions.
CREATE TRIGGER signed_transaction_intents_solana_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'solana'::text)) EXECUTE FUNCTION public.validate_new_solana_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_solana_guard ON public.signed_transaction_intents IS
    'Rule: a Solana payout intent carries its asset''s shape and mint, has the treasury pay its fee, and is signed '
    'again only once the earlier blockhash expired past the scanner''s rewind and the earlier send is not on chain.'
    ' Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = ''solana''::text)), '
    'running validate_new_solana_transaction_intent. Without it: a payout could be paid twice: Solana has no nonce,'
    ' so two signings are two includable transactions.';
