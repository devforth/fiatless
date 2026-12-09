-- Rule: unswept_deposit_credits follows a transaction whose state, confirmation time or network changes.
-- Mechanism: kept total, per row on chain_transactions. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a credit would be swept by its transaction's old state.
CREATE OR REPLACE FUNCTION public.owe_credits_of_changed_transaction() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM public.refresh_unswept_deposit_credits(ARRAY(
        SELECT credit.id
          FROM public.chain_events AS event
         CROSS JOIN LATERAL (
               SELECT credit.id, credit.wallet_id, credit.kind, credit.amount
                 FROM public.chain_effects AS credit WHERE credit.event_id = event.id
               OFFSET 0) AS credit
         WHERE event.chain_transaction_id = NEW.id
           AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
           -- Only a credit that may be owed now or that the list holds, as the events' trigger reads them.
           AND (NEW.state = 'confirmed' AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
                OR EXISTS (SELECT 1 FROM public.unswept_deposit_credits AS kept WHERE kept.chain_effect_id = credit.id))));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.owe_credits_of_changed_transaction() IS
    'Rule: unswept_deposit_credits follows a transaction whose state, confirmation time or network changes. '
    'Mechanism: kept total, per row on chain_transactions. It runs with JIT and sequential scans off '
    '(definitions/README.md, Planner settings). Without it: a credit would be swept by its transaction''s old '
    'state.';

REVOKE ALL ON FUNCTION public.owe_credits_of_changed_transaction() FROM PUBLIC;

-- Rule: unswept_deposit_credits follows a transaction whose state, confirmation time or network changes.
-- Mechanism: kept total: AFTER UPDATE OF state, confirmed_at, blockchain_id row trigger, when ((OLD.state,
--   OLD.confirmed_at, OLD.blockchain_id) IS DISTINCT FROM (NEW.state, NEW.confirmed_at, NEW.blockchain_id)),
--   running owe_credits_of_changed_transaction.
-- Without it: a credit would be swept by its transaction's old state.
CREATE OR REPLACE TRIGGER chain_transactions_owe_deposit_credits
    AFTER UPDATE OF state, confirmed_at, blockchain_id ON public.chain_transactions
    FOR EACH ROW
    WHEN ((OLD.state, OLD.confirmed_at, OLD.blockchain_id) IS DISTINCT FROM (NEW.state, NEW.confirmed_at, NEW.blockchain_id))
    EXECUTE FUNCTION public.owe_credits_of_changed_transaction();
COMMENT ON TRIGGER chain_transactions_owe_deposit_credits ON public.chain_transactions IS
    'Rule: unswept_deposit_credits follows a transaction whose state, confirmation time or network changes. '
    'Mechanism: kept total: AFTER UPDATE OF state, confirmed_at, blockchain_id row trigger, when ((OLD.state, '
    'OLD.confirmed_at, OLD.blockchain_id) IS DISTINCT FROM (NEW.state, NEW.confirmed_at, NEW.blockchain_id)), '
    'running owe_credits_of_changed_transaction. Without it: a credit would be swept by its transaction''s old '
    'state.';
