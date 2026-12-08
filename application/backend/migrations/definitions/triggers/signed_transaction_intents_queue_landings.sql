-- Rule: a new payout intent queues the transactions already landed with its hash.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_landings_of_payout_intents.
-- Without it: a payout whose transaction landed before its intent was recorded would never be settled.
CREATE TRIGGER signed_transaction_intents_queue_landings AFTER INSERT ON public.signed_transaction_intents REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_payout_intents();
COMMENT ON TRIGGER signed_transaction_intents_queue_landings ON public.signed_transaction_intents IS
    'Rule: a new payout intent queues the transactions already landed with its hash. Mechanism: kept total: AFTER '
    'INSERT statement trigger running queue_landings_of_payout_intents. Without it: a payout whose transaction '
    'landed before its intent was recorded would never be settled.';
