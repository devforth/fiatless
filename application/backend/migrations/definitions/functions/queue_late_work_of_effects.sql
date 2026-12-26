-- Rule: an effect whose wallet is named later queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total, per statement on chain_effects.
-- Without it: money whose wallet is named after its payment confirmed would never be posted.
CREATE OR REPLACE FUNCTION public.queue_late_work_of_effects() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT DISTINCT event.chain_transaction_id, event.blockchain_id
      FROM changed
      JOIN public.chain_events AS event ON event.id = changed.event_id AND event.blockchain_id = changed.blockchain_id
     WHERE event.chain_transaction_id IS NOT NULL
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.queue_late_work_of_effects() IS
    'Rule: an effect whose wallet is named later queues its transaction for the confirmation worker''s late pass. '
    'Mechanism: kept total, per statement on chain_effects. Without it: money whose wallet is named after its '
    'payment confirmed would never be posted.';

REVOKE ALL ON FUNCTION public.queue_late_work_of_effects() FROM PUBLIC;

-- Rule: an effect whose wallet is named later queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER UPDATE statement trigger running queue_late_work_of_effects.
-- Without it: money whose wallet is named after its payment confirmed would never be posted.
CREATE OR REPLACE TRIGGER chain_effects_queue_late_work AFTER UPDATE ON public.chain_effects REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_effects();
COMMENT ON TRIGGER chain_effects_queue_late_work ON public.chain_effects IS
    'Rule: an effect whose wallet is named later queues its transaction for the confirmation worker''s late pass. '
    'Mechanism: kept total: AFTER UPDATE statement trigger running queue_late_work_of_effects. Without it: money '
    'whose wallet is named after its payment confirmed would never be posted.';
