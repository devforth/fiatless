-- Rule: wallet_activity follows the movements a statement inserts, deletes, or changes the time of.
-- Mechanism: kept total, per statement on wallet_movements: recounts the wallets of those movements. It runs with JIT
--   off (definitions/README.md, Planner settings).
-- Without it: the Wallets list would date a wallet by a movement it no longer has, or miss its newest.
CREATE OR REPLACE FUNCTION public.recount_wallet_activity_of_changed_movements() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        PERFORM public.recount_wallet_activity(ARRAY(SELECT DISTINCT moved.wallet_id FROM new_movements AS moved));
    ELSIF TG_OP = 'DELETE' THEN
        PERFORM public.recount_wallet_activity(ARRAY(SELECT DISTINCT moved.wallet_id FROM old_movements AS moved));
    ELSE
        -- Only a movement whose time or key changed can change a date: an amount alone never does.
        PERFORM public.recount_wallet_activity(ARRAY(
            SELECT DISTINCT changed.wallet_id
              FROM ((SELECT wallet_id, chain_asset_id, chain_transaction_id, event_time FROM old_movements
                     EXCEPT SELECT wallet_id, chain_asset_id, chain_transaction_id, event_time FROM new_movements)
                    UNION ALL
                    (SELECT wallet_id, chain_asset_id, chain_transaction_id, event_time FROM new_movements
                     EXCEPT SELECT wallet_id, chain_asset_id, chain_transaction_id, event_time FROM old_movements))
                   AS changed));
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_activity_of_changed_movements() IS
    'Rule: wallet_activity follows the movements a statement inserts, deletes, or changes the time of. Mechanism: '
    'kept total, per statement on wallet_movements: recounts the wallets of those movements. It runs with JIT off '
    '(definitions/README.md, Planner settings). Without it: the Wallets list would date a wallet by a movement it no '
    'longer has, or miss its newest.';

REVOKE ALL ON FUNCTION public.recount_wallet_activity_of_changed_movements() FROM PUBLIC;

-- Rule: wallet_activity follows the movements a statement inserts.
-- Mechanism: kept total: AFTER INSERT statement trigger running recount_wallet_activity_of_changed_movements.
-- Without it: the Wallets list would miss a wallet's newest movement.
CREATE OR REPLACE TRIGGER wallet_movements_recount_wallet_activity AFTER INSERT ON public.wallet_movements REFERENCING NEW TABLE AS new_movements FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_activity_of_changed_movements();
COMMENT ON TRIGGER wallet_movements_recount_wallet_activity ON public.wallet_movements IS
    'Rule: wallet_activity follows the movements a statement inserts. Mechanism: kept total: AFTER INSERT statement '
    'trigger running recount_wallet_activity_of_changed_movements. Without it: the Wallets list would miss a '
    'wallet''s newest movement.';

-- Rule: wallet_activity follows the movements a statement changes the time of.
-- Mechanism: kept total: AFTER UPDATE statement trigger running recount_wallet_activity_of_changed_movements.
-- Without it: the Wallets list would date a wallet by a movement's old time.
CREATE OR REPLACE TRIGGER wallet_movements_recount_changed_wallet_activity AFTER UPDATE ON public.wallet_movements REFERENCING OLD TABLE AS old_movements NEW TABLE AS new_movements FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_activity_of_changed_movements();
COMMENT ON TRIGGER wallet_movements_recount_changed_wallet_activity ON public.wallet_movements IS
    'Rule: wallet_activity follows the movements a statement changes the time of. Mechanism: kept total: AFTER '
    'UPDATE statement trigger running recount_wallet_activity_of_changed_movements. Without it: the Wallets list '
    'would date a wallet by a movement''s old time.';

-- Rule: wallet_activity follows the movements a statement deletes.
-- Mechanism: kept total: AFTER DELETE statement trigger running recount_wallet_activity_of_changed_movements.
-- Without it: the Wallets list would date a wallet by a movement it no longer has.
CREATE OR REPLACE TRIGGER wallet_movements_recount_deleted_wallet_activity AFTER DELETE ON public.wallet_movements REFERENCING OLD TABLE AS old_movements FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_activity_of_changed_movements();
COMMENT ON TRIGGER wallet_movements_recount_deleted_wallet_activity ON public.wallet_movements IS
    'Rule: wallet_activity follows the movements a statement deletes. Mechanism: kept total: AFTER DELETE statement '
    'trigger running recount_wallet_activity_of_changed_movements. Without it: the Wallets list would date a wallet '
    'by a movement it no longer has.';
