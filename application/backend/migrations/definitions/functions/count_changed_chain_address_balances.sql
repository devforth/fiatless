-- Rule: chain_address_balances follows each event that becomes, or stops being, canonical and confirmed.
-- Mechanism: kept total, per statement on chain_events. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: an address's confirmed balance would miss a confirmation or a reorg.
CREATE OR REPLACE FUNCTION public.count_changed_chain_address_balances() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed_amount)
    SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(changed.sign * effect.amount)
      FROM (SELECT counted.id, counted.blockchain_id, sum(counted.sign) AS sign
              FROM (SELECT event.id, event.blockchain_id, 1 AS sign FROM new_events AS event
                     WHERE event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
                       AND event.block_position IS NOT NULL
                    UNION ALL
                    SELECT event.id, event.blockchain_id, -1 FROM old_events AS event
                     WHERE event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
                       AND event.block_position IS NOT NULL) AS counted
             GROUP BY 1, 2
            HAVING sum(counted.sign) <> 0) AS changed
     CROSS JOIN LATERAL (
           SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, effect.amount, effect.kind
             FROM public.chain_effects AS effect WHERE effect.event_id = changed.id
           OFFSET 0) AS effect
     WHERE effect.blockchain_id = changed.blockchain_id AND effect.kind IN ('balance_delta', 'fee')
     GROUP BY 1, 2, 3
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed_amount = balance.confirmed_amount + EXCLUDED.confirmed_amount;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.count_changed_chain_address_balances() IS
    'Rule: chain_address_balances follows each event that becomes, or stops being, canonical and confirmed. '
    'Mechanism: kept total, per statement on chain_events. It runs with JIT and sequential scans off '
    '(definitions/README.md, Planner settings). Without it: an address''s confirmed balance would miss a '
    'confirmation or a reorg.';

REVOKE ALL ON FUNCTION public.count_changed_chain_address_balances() FROM PUBLIC;

-- Rule: chain_address_balances follows each event that becomes, or stops being, canonical and confirmed.
-- Mechanism: kept total: AFTER UPDATE statement trigger running count_changed_chain_address_balances.
-- Without it: an address's confirmed balance would miss a confirmation or a reorg.
CREATE OR REPLACE TRIGGER chain_events_count_address_balances AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events FOR EACH STATEMENT EXECUTE FUNCTION public.count_changed_chain_address_balances();
COMMENT ON TRIGGER chain_events_count_address_balances ON public.chain_events IS
    'Rule: chain_address_balances follows each event that becomes, or stops being, canonical and confirmed. '
    'Mechanism: kept total: AFTER UPDATE statement trigger running count_changed_chain_address_balances. Without '
    'it: an address''s confirmed balance would miss a confirmation or a reorg.';
