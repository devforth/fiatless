-- Rule: wallet_movements drops the movements of deleted wallets.
-- Mechanism: kept total, per statement on wallets. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a deleted wallet's movements would stay listed.
CREATE OR REPLACE FUNCTION public.forget_movements_of_deleted_wallets() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.wallet_movements AS kept WHERE kept.wallet_id = ANY (ARRAY(SELECT deleted.id FROM deleted));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.forget_movements_of_deleted_wallets() IS
    'Rule: wallet_movements drops the movements of deleted wallets. Mechanism: kept total, per statement on '
    'wallets. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a '
    'deleted wallet''s movements would stay listed.';

REVOKE ALL ON FUNCTION public.forget_movements_of_deleted_wallets() FROM PUBLIC;

-- Rule: wallet_movements drops the movements of deleted wallets.
-- Mechanism: kept total: AFTER DELETE statement trigger running forget_movements_of_deleted_wallets.
-- Without it: a deleted wallet's movements would stay listed.
CREATE OR REPLACE TRIGGER wallets_forget_wallet_movements AFTER DELETE ON public.wallets REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_movements_of_deleted_wallets();
COMMENT ON TRIGGER wallets_forget_wallet_movements ON public.wallets IS
    'Rule: wallet_movements drops the movements of deleted wallets. Mechanism: kept total: AFTER DELETE statement '
    'trigger running forget_movements_of_deleted_wallets. Without it: a deleted wallet''s movements would stay '
    'listed.';
