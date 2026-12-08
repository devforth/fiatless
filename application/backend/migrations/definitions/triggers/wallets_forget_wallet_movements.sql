-- Rule: wallet_movements drops the movements of deleted wallets.
-- Mechanism: kept total: AFTER DELETE statement trigger running forget_movements_of_deleted_wallets.
-- Without it: a deleted wallet's movements would stay listed.
CREATE TRIGGER wallets_forget_wallet_movements AFTER DELETE ON public.wallets REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_movements_of_deleted_wallets();
COMMENT ON TRIGGER wallets_forget_wallet_movements ON public.wallets IS
    'Rule: wallet_movements drops the movements of deleted wallets. Mechanism: kept total: AFTER DELETE statement '
    'trigger running forget_movements_of_deleted_wallets. Without it: a deleted wallet''s movements would stay '
    'listed.';
