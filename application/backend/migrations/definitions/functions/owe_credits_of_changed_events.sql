-- Rule: unswept_deposit_credits follows each event whose canonicality or finality changes.
-- Mechanism: kept total, per statement on chain_events. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a credit would be swept before it confirmed, or kept after a reorg took it.
CREATE OR REPLACE FUNCTION public.owe_credits_of_changed_events() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    owed uuid[];
BEGIN
    SELECT array_agg(credit.id) INTO owed
      FROM (SELECT changed.id, changed.status, changed.finality, changed.chain_transaction_id
              FROM (SELECT event.id, event.status, event.finality, event.chain_transaction_id, event.blockchain_id,
                           1 AS sign
                      FROM new_events AS event
                    UNION ALL
                    SELECT event.id, event.status, event.finality, event.chain_transaction_id, event.blockchain_id, -1
                      FROM old_events AS event) AS changed
             GROUP BY changed.id, changed.status, changed.finality, changed.chain_transaction_id, changed.blockchain_id
            HAVING sum(changed.sign) = 1) AS now_event
     CROSS JOIN LATERAL (
           SELECT credit.id, credit.wallet_id, credit.kind, credit.amount
             FROM public.chain_effects AS credit WHERE credit.event_id = now_event.id
           OFFSET 0) AS credit
     WHERE credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
       -- Only a credit that may be owed now or that the list holds: a confirmation writes the transaction and its
       -- events, and the first of them finds the other not confirmed yet.
       AND (now_event.status = 'canonical' AND now_event.finality IN ('confirmed', 'finalized')
            AND EXISTS (SELECT 1
                          FROM (SELECT chain_tx.state FROM public.chain_transactions AS chain_tx
                                 WHERE chain_tx.id = now_event.chain_transaction_id
                                OFFSET 0) AS chain_tx
                         WHERE chain_tx.state = 'confirmed')
            OR EXISTS (SELECT 1 FROM public.unswept_deposit_credits AS kept WHERE kept.chain_effect_id = credit.id));
    IF owed IS NOT NULL THEN
        PERFORM public.refresh_unswept_deposit_credits(owed);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.owe_credits_of_changed_events() IS
    'Rule: unswept_deposit_credits follows each event whose canonicality or finality changes. Mechanism: kept '
    'total, per statement on chain_events. It runs with JIT and sequential scans off (definitions/README.md, '
    'Planner settings). Without it: a credit would be swept before it confirmed, or kept after a reorg took it.';

REVOKE ALL ON FUNCTION public.owe_credits_of_changed_events() FROM PUBLIC;

-- Rule: unswept_deposit_credits follows each event whose canonicality or finality changes.
-- Mechanism: kept total: AFTER UPDATE statement trigger running owe_credits_of_changed_events.
-- Without it: a credit would be swept before it confirmed, or kept after a reorg took it.
CREATE OR REPLACE TRIGGER chain_events_owe_deposit_credits AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events FOR EACH STATEMENT EXECUTE FUNCTION public.owe_credits_of_changed_events();
COMMENT ON TRIGGER chain_events_owe_deposit_credits ON public.chain_events IS
    'Rule: unswept_deposit_credits follows each event whose canonicality or finality changes. Mechanism: kept '
    'total: AFTER UPDATE statement trigger running owe_credits_of_changed_events. Without it: a credit would be '
    'swept before it confirmed, or kept after a reorg took it.';
