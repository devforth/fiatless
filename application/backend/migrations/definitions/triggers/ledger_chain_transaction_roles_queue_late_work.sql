-- Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions.
-- Without it: a transaction whose facts arrived late would never be posted.
CREATE TRIGGER ledger_chain_transaction_roles_queue_late_work AFTER INSERT ON public.ledger_chain_transaction_roles REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
COMMENT ON TRIGGER ledger_chain_transaction_roles_queue_late_work ON public.ledger_chain_transaction_roles IS
    'Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker''s late '
    'pass. Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions. Without '
    'it: a transaction whose facts arrived late would never be posted.';
