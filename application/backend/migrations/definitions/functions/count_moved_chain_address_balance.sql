-- Rule: an effect whose address, asset, amount or network changes moves its count in chain_address_balances, and
--   the treasury's posted totals follow when it was posted.
-- Mechanism: kept total, per row on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a corrected effect would be counted at its old address or amount.
CREATE OR REPLACE FUNCTION public.count_moved_chain_address_balance() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.ledger_postings AS posting WHERE posting.chain_effect_id = NEW.id) THEN
        PERFORM public.recount_treasury_posted_balances(network)
           FROM (SELECT DISTINCT unnest(ARRAY[OLD.blockchain_id, NEW.blockchain_id]) AS network) AS moved;
    END IF;
    INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed_amount)
    SELECT moved.blockchain_id, moved.chain_asset_id, moved.address, sum(moved.amount)
      FROM (SELECT OLD.blockchain_id, OLD.chain_asset_id, OLD.address, -OLD.amount AS amount, OLD.kind, OLD.event_id
            UNION ALL
            SELECT NEW.blockchain_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind, NEW.event_id) AS moved
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.status, event.finality, event.block_position
             FROM public.chain_events AS event WHERE event.id = moved.event_id
           OFFSET 0) AS event
     WHERE moved.kind IN ('balance_delta', 'fee') AND event.blockchain_id = moved.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND event.block_position IS NOT NULL
     GROUP BY 1, 2, 3
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed_amount = balance.confirmed_amount + EXCLUDED.confirmed_amount;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.count_moved_chain_address_balance() IS
    'Rule: an effect whose address, asset, amount or network changes moves its count in chain_address_balances, and'
    ' the treasury''s posted totals follow when it was posted. Mechanism: kept total, per row on chain_effects. It '
    'runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a corrected '
    'effect would be counted at its old address or amount.';

REVOKE ALL ON FUNCTION public.count_moved_chain_address_balance() FROM PUBLIC;

-- Rule: an effect whose address, asset, amount or network changes moves its count in chain_address_balances, and
--   the treasury's posted totals follow when it was posted.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind row
--   trigger, when ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind) IS
--   DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind)),
--   running count_moved_chain_address_balance.
-- Without it: a corrected effect would be counted at its old address or amount.
CREATE OR REPLACE TRIGGER chain_effects_move_address_balance
    AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind ON public.chain_effects
    FOR EACH ROW
    WHEN ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind)
          IS DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind))
    EXECUTE FUNCTION public.count_moved_chain_address_balance();
COMMENT ON TRIGGER chain_effects_move_address_balance ON public.chain_effects IS
    'Rule: an effect whose address, asset, amount or network changes moves its count in chain_address_balances, and'
    ' the treasury''s posted totals follow when it was posted. Mechanism: kept total: AFTER UPDATE OF '
    'blockchain_id, event_id, chain_asset_id, address, amount, kind row trigger, when ((OLD.blockchain_id, '
    'OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind) IS DISTINCT FROM (NEW.blockchain_id, '
    'NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind)), running '
    'count_moved_chain_address_balance. Without it: a corrected effect would be counted at its old address or '
    'amount.';
