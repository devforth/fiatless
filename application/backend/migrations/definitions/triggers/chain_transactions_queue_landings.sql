-- Rule: a new chain transaction with the hash of an intent this system signed is queued as a landing.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_landings_of_inserted_transactions.
-- Without it: a payout or sweep whose transaction landed would never be settled or linked.
CREATE TRIGGER chain_transactions_queue_landings AFTER INSERT ON public.chain_transactions REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_inserted_transactions();
COMMENT ON TRIGGER chain_transactions_queue_landings ON public.chain_transactions IS
    'Rule: a new chain transaction with the hash of an intent this system signed is queued as a landing. Mechanism:'
    ' kept total: AFTER INSERT statement trigger running queue_landings_of_inserted_transactions. Without it: a '
    'payout or sweep whose transaction landed would never be settled or linked.';
