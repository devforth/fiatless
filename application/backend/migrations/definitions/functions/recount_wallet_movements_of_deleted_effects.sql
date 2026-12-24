-- Rule: wallet_movements drops what deleted effects moved.
-- Mechanism: kept total, per statement on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a deleted effect would stay in a wallet's movements.
CREATE OR REPLACE FUNCTION public.recount_wallet_movements_of_deleted_effects() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM public.recount_wallet_movements(ARRAY(
        SELECT DISTINCT event.chain_transaction_id
          FROM deleted AS effect
         CROSS JOIN LATERAL (
               SELECT event.chain_transaction_id FROM public.chain_events AS event WHERE event.id = effect.event_id
               OFFSET 0) AS event
         WHERE event.chain_transaction_id IS NOT NULL));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_movements_of_deleted_effects() IS
    'Rule: wallet_movements drops what deleted effects moved. Mechanism: kept total, per statement on '
    'chain_effects. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without '
    'it: a deleted effect would stay in a wallet''s movements.';

REVOKE ALL ON FUNCTION public.recount_wallet_movements_of_deleted_effects() FROM PUBLIC;

-- Rule: wallet_movements drops what deleted effects moved.
-- Mechanism: kept total: AFTER DELETE statement trigger running recount_wallet_movements_of_deleted_effects.
-- Without it: a deleted effect would stay in a wallet's movements.
CREATE OR REPLACE TRIGGER chain_effects_recount_deleted_wallet_movements AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_movements_of_deleted_effects();
COMMENT ON TRIGGER chain_effects_recount_deleted_wallet_movements ON public.chain_effects IS
    'Rule: wallet_movements drops what deleted effects moved. Mechanism: kept total: AFTER DELETE statement trigger'
    ' running recount_wallet_movements_of_deleted_effects. Without it: a deleted effect would stay in a wallet''s '
    'movements.';
