-- Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions.
-- Without it: a transaction whose facts arrived late would never be posted.
CREATE TRIGGER bitcoin_sweep_transaction_links_queue_late_work AFTER INSERT ON public.bitcoin_sweep_transaction_links REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
COMMENT ON TRIGGER bitcoin_sweep_transaction_links_queue_late_work ON public.bitcoin_sweep_transaction_links IS
    'Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker''s late '
    'pass. Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions. Without '
    'it: a transaction whose facts arrived late would never be posted.';
