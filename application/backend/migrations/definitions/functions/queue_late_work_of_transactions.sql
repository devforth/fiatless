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
