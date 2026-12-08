-- Rule: unswept_deposit_credits follows each credit effect whose wallet, amount, asset or event changes.
-- Mechanism: kept total: AFTER UPDATE statement trigger running owe_changed_deposit_credits.
-- Without it: the sweep planner would sweep a credit that moved, or miss one that arrived.
CREATE TRIGGER chain_effects_owe_changed_deposit_credits AFTER UPDATE ON public.chain_effects REFERENCING OLD TABLE AS old_effects NEW TABLE AS new_effects FOR EACH STATEMENT EXECUTE FUNCTION public.owe_changed_deposit_credits();
COMMENT ON TRIGGER chain_effects_owe_changed_deposit_credits ON public.chain_effects IS
    'Rule: unswept_deposit_credits follows each credit effect whose wallet, amount, asset or event changes. '
    'Mechanism: kept total: AFTER UPDATE statement trigger running owe_changed_deposit_credits. Without it: the '
    'sweep planner would sweep a credit that moved, or miss one that arrived.';
