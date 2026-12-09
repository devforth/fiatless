-- Rule: a treasury funding gate queues the confirmed, unposted transactions at the treasury address in its asset.
-- Mechanism: kept total, per row on treasury_funding_gates.
-- Without it: treasury deposits waiting on the gate would stay unposted.
CREATE OR REPLACE FUNCTION public.queue_late_work_of_gate() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT DISTINCT event.chain_transaction_id, event.blockchain_id
      FROM public.treasury_funding_networks AS treasury
      JOIN public.wallets AS ours ON ours.meta_id = treasury.meta_id
     CROSS JOIN LATERAL (
         SELECT effect.id, effect.event_id
           FROM public.chain_effects AS effect
          WHERE effect.chain_asset_id = NEW.chain_asset_id AND effect.blockchain_id = NEW.blockchain_id
            AND effect.address = CASE WHEN treasury.namespace = 'eip155' THEN lower(ours.address)
                                      ELSE ours.address END
            AND effect.wallet_id IS NULL
         OFFSET 0) AS moved
      JOIN public.chain_events AS event ON event.id = moved.event_id AND event.blockchain_id = NEW.blockchain_id
      JOIN public.chain_transactions AS transaction
        ON transaction.id = event.chain_transaction_id AND transaction.blockchain_id = event.blockchain_id
       AND transaction.state = 'confirmed'
     WHERE treasury.blockchain_id = NEW.blockchain_id
       AND NOT EXISTS (SELECT 1 FROM public.ledger_postings AS posting WHERE posting.chain_effect_id = moved.id)
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.queue_late_work_of_gate() IS
    'Rule: a treasury funding gate queues the confirmed, unposted transactions at the treasury address in its '
    'asset. Mechanism: kept total, per row on treasury_funding_gates. Without it: treasury deposits waiting on the '
    'gate would stay unposted.';

REVOKE ALL ON FUNCTION public.queue_late_work_of_gate() FROM PUBLIC;

-- Rule: a treasury funding gate queues the confirmed, unposted transactions at the treasury address in its asset.
-- Mechanism: kept total: AFTER INSERT row trigger running queue_late_work_of_gate.
-- Without it: treasury deposits waiting on the gate would stay unposted.
CREATE OR REPLACE TRIGGER treasury_funding_gates_queue_late_work AFTER INSERT ON public.treasury_funding_gates FOR EACH ROW EXECUTE FUNCTION public.queue_late_work_of_gate();
COMMENT ON TRIGGER treasury_funding_gates_queue_late_work ON public.treasury_funding_gates IS
    'Rule: a treasury funding gate queues the confirmed, unposted transactions at the treasury address in its '
    'asset. Mechanism: kept total: AFTER INSERT row trigger running queue_late_work_of_gate. Without it: treasury '
    'deposits waiting on the gate would stay unposted.';
