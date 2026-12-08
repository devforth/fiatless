-- Rule: a Bitcoin payout intent binds its signed intent, its payout's asset and its own active reservation, spends
--   exactly the reserved coins, and a second intent spends the same coins.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_bitcoin_transaction_intent.
-- Without it: a payout could be signed twice over different coins and paid twice: a signed Bitcoin transaction
--   never expires.
CREATE TRIGGER bitcoin_transaction_intents_validate BEFORE INSERT ON public.bitcoin_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_transaction_intent();
COMMENT ON TRIGGER bitcoin_transaction_intents_validate ON public.bitcoin_transaction_intents IS
    'Rule: a Bitcoin payout intent binds its signed intent, its payout''s asset and its own active reservation, '
    'spends exactly the reserved coins, and a second intent spends the same coins. Mechanism: row lock: BEFORE '
    'INSERT row trigger running validate_new_bitcoin_transaction_intent. Without it: a payout could be signed twice'
    ' over different coins and paid twice: a signed Bitcoin transaction never expires.';
