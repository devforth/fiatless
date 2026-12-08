-- Rule: wallet_movements follows an effect whose address, amount or wallet changes.
-- Mechanism: kept total, per row on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a corrected effect would stay listed at its old wallet.
CREATE OR REPLACE FUNCTION public.recount_wallet_movements_of_moved_effect() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM public.recount_wallet_movements(ARRAY(
        SELECT event.chain_transaction_id FROM public.chain_events AS event
         WHERE event.id IN (OLD.event_id, NEW.event_id) AND event.chain_transaction_id IS NOT NULL));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_movements_of_moved_effect() IS
    'Rule: wallet_movements follows an effect whose address, amount or wallet changes. Mechanism: kept total, per '
    'row on chain_effects. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). '
    'Without it: a corrected effect would stay listed at its old wallet.';

REVOKE ALL ON FUNCTION public.recount_wallet_movements_of_moved_effect() FROM PUBLIC;
