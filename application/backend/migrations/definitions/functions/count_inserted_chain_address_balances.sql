-- Rule: chain_address_balances counts each new effect of a canonical, confirmed event.
-- Mechanism: kept total, per statement on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: an address's confirmed balance would miss effects written to an already confirmed event.
CREATE OR REPLACE FUNCTION public.count_inserted_chain_address_balances() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed_amount)
    SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(effect.amount)
      FROM inserted AS effect
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.status, event.finality, event.block_position
             FROM public.chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND event.block_position IS NOT NULL
     GROUP BY 1, 2, 3
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed_amount = balance.confirmed_amount + EXCLUDED.confirmed_amount;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.count_inserted_chain_address_balances() IS
    'Rule: chain_address_balances counts each new effect of a canonical, confirmed event. Mechanism: kept total, '
    'per statement on chain_effects. It runs with JIT and sequential scans off (definitions/README.md, Planner '
    'settings). Without it: an address''s confirmed balance would miss effects written to an already confirmed '
    'event.';

REVOKE ALL ON FUNCTION public.count_inserted_chain_address_balances() FROM PUBLIC;

-- Rule: chain_address_balances counts each new effect of a canonical, confirmed event.
-- Mechanism: kept total: AFTER INSERT statement trigger running count_inserted_chain_address_balances.
-- Without it: an address's confirmed balance would miss effects written to an already confirmed event.
CREATE OR REPLACE TRIGGER chain_effects_count_address_balances AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.count_inserted_chain_address_balances();
COMMENT ON TRIGGER chain_effects_count_address_balances ON public.chain_effects IS
    'Rule: chain_address_balances counts each new effect of a canonical, confirmed event. Mechanism: kept total: '
    'AFTER INSERT statement trigger running count_inserted_chain_address_balances. Without it: an address''s '
    'confirmed balance would miss effects written to an already confirmed event.';
