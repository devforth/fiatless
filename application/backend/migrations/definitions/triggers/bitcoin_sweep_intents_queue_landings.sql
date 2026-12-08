-- Rule: a new Bitcoin sweep intent queues the transactions already landed with its txid.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_landings_of_bitcoin_sweep_intents.
-- Without it: a consolidation that landed before its intent was recorded would never be linked.
CREATE TRIGGER bitcoin_sweep_intents_queue_landings AFTER INSERT ON public.bitcoin_sweep_intents REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_bitcoin_sweep_intents();
COMMENT ON TRIGGER bitcoin_sweep_intents_queue_landings ON public.bitcoin_sweep_intents IS
    'Rule: a new Bitcoin sweep intent queues the transactions already landed with its txid. Mechanism: kept total: '
    'AFTER INSERT statement trigger running queue_landings_of_bitcoin_sweep_intents. Without it: a consolidation '
    'that landed before its intent was recorded would never be linked.';
