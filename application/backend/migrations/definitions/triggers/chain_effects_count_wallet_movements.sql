-- Rule: wallet_movements counts each new effect at a customer wallet's address.
-- Mechanism: kept total: AFTER INSERT statement trigger running count_inserted_wallet_movements.
-- Without it: a wallet's movement list would miss new transfers.
CREATE TRIGGER chain_effects_count_wallet_movements AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.count_inserted_wallet_movements();
COMMENT ON TRIGGER chain_effects_count_wallet_movements ON public.chain_effects IS
    'Rule: wallet_movements counts each new effect at a customer wallet''s address. Mechanism: kept total: AFTER '
    'INSERT statement trigger running count_inserted_wallet_movements. Without it: a wallet''s movement list would '
    'miss new transfers.';
