-- Rule: wallet_movements drops what deleted effects moved.
-- Mechanism: kept total: AFTER DELETE statement trigger running recount_wallet_movements_of_deleted_effects.
-- Without it: a deleted effect would stay in a wallet's movements.
CREATE TRIGGER chain_effects_recount_deleted_wallet_movements AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_movements_of_deleted_effects();
COMMENT ON TRIGGER chain_effects_recount_deleted_wallet_movements ON public.chain_effects IS
    'Rule: wallet_movements drops what deleted effects moved. Mechanism: kept total: AFTER DELETE statement trigger'
    ' running recount_wallet_movements_of_deleted_effects. Without it: a deleted effect would stay in a wallet''s '
    'movements.';
