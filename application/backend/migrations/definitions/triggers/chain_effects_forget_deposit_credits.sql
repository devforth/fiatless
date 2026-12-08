-- Rule: unswept_deposit_credits drops the credits of deleted effects.
-- Mechanism: kept total: AFTER DELETE statement trigger running forget_deleted_deposit_credits.
-- Without it: a deleted credit would still read as waiting to be swept.
CREATE TRIGGER chain_effects_forget_deposit_credits AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_deleted_deposit_credits();
COMMENT ON TRIGGER chain_effects_forget_deposit_credits ON public.chain_effects IS
    'Rule: unswept_deposit_credits drops the credits of deleted effects. Mechanism: kept total: AFTER DELETE '
    'statement trigger running forget_deleted_deposit_credits. Without it: a deleted credit would still read as '
    'waiting to be swept.';
