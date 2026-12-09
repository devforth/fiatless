-- Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total, per statement.
-- Without it: a transaction whose facts arrived late would never be posted.
CREATE OR REPLACE FUNCTION public.queue_late_work_of_transactions() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT DISTINCT changed.chain_transaction_id, changed.blockchain_id
      FROM changed
     WHERE changed.chain_transaction_id IS NOT NULL
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.queue_late_work_of_transactions() IS
    'Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker''s late '
    'pass. Mechanism: kept total, per statement. Without it: a transaction whose facts arrived late would never be '
    'posted.';

REVOKE ALL ON FUNCTION public.queue_late_work_of_transactions() FROM PUBLIC;

-- Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions.
-- Without it: a transaction whose facts arrived late would never be posted.
CREATE OR REPLACE TRIGGER bitcoin_sweep_transaction_links_queue_late_work AFTER INSERT ON public.bitcoin_sweep_transaction_links REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
COMMENT ON TRIGGER bitcoin_sweep_transaction_links_queue_late_work ON public.bitcoin_sweep_transaction_links IS
    'Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker''s late '
    'pass. Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions. Without '
    'it: a transaction whose facts arrived late would never be posted.';

-- Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions.
-- Without it: a transaction whose facts arrived late would never be posted.
CREATE OR REPLACE TRIGGER chain_events_queue_late_work_insert AFTER INSERT ON public.chain_events REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
COMMENT ON TRIGGER chain_events_queue_late_work_insert ON public.chain_events IS
    'Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker''s late '
    'pass. Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions. Without '
    'it: a transaction whose facts arrived late would never be posted.';

-- Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER UPDATE statement trigger running queue_late_work_of_transactions.
-- Without it: a transaction whose facts arrived late would never be posted.
CREATE OR REPLACE TRIGGER chain_events_queue_late_work_update AFTER UPDATE ON public.chain_events REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
COMMENT ON TRIGGER chain_events_queue_late_work_update ON public.chain_events IS
    'Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker''s late '
    'pass. Mechanism: kept total: AFTER UPDATE statement trigger running queue_late_work_of_transactions. Without '
    'it: a transaction whose facts arrived late would never be posted.';

-- Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions.
-- Without it: a transaction whose facts arrived late would never be posted.
CREATE OR REPLACE TRIGGER ledger_chain_transaction_roles_queue_late_work AFTER INSERT ON public.ledger_chain_transaction_roles REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
COMMENT ON TRIGGER ledger_chain_transaction_roles_queue_late_work ON public.ledger_chain_transaction_roles IS
    'Rule: a new or changed event, role or sweep link queues its transaction for the confirmation worker''s late '
    'pass. Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_transactions. Without '
    'it: a transaction whose facts arrived late would never be posted.';
