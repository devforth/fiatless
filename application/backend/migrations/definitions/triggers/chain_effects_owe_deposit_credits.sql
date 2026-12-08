-- Rule: unswept_deposit_credits counts each new positive balance effect at a customer wallet.
-- Mechanism: kept total: AFTER INSERT statement trigger running owe_inserted_deposit_credits.
-- Without it: a deposit would never be offered to the sweep planner.
CREATE TRIGGER chain_effects_owe_deposit_credits AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.owe_inserted_deposit_credits();
COMMENT ON TRIGGER chain_effects_owe_deposit_credits ON public.chain_effects IS
    'Rule: unswept_deposit_credits counts each new positive balance effect at a customer wallet. Mechanism: kept '
    'total: AFTER INSERT statement trigger running owe_inserted_deposit_credits. Without it: a deposit would never '
    'be offered to the sweep planner.';
