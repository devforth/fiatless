-- Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER UPDATE statement trigger running queue_late_work_of_transactions.
-- Without it: a transaction whose facts arrived late would never be posted.
CREATE TRIGGER chain_events_queue_late_work_update AFTER UPDATE ON public.chain_events REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
COMMENT ON TRIGGER chain_events_queue_late_work_update ON public.chain_events IS
    'Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker''s late '
    'pass. Mechanism: kept total: AFTER UPDATE statement trigger running queue_late_work_of_transactions. Without '
    'it: a transaction whose facts arrived late would never be posted.';
