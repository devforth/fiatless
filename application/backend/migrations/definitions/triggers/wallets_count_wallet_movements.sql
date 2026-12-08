-- Rule: a new wallet's movement list starts with the effects already at its address.
-- Mechanism: kept total: AFTER INSERT statement trigger running count_movements_of_inserted_wallets.
-- Without it: a wallet created after money reached its address would show none of it.
CREATE TRIGGER wallets_count_wallet_movements AFTER INSERT ON public.wallets REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.count_movements_of_inserted_wallets();
COMMENT ON TRIGGER wallets_count_wallet_movements ON public.wallets IS
    'Rule: a new wallet''s movement list starts with the effects already at its address. Mechanism: kept total: '
    'AFTER INSERT statement trigger running count_movements_of_inserted_wallets. Without it: a wallet created after'
    ' money reached its address would show none of it.';
