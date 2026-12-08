-- Rule: unswept_deposit_credits follows a change to a network's sweep policy.
-- Mechanism: kept total: AFTER UPDATE OF enabled row trigger, when ((old.enabled IS DISTINCT FROM new.enabled)),
--   running owe_credits_of_changed_sweep_policy.
-- Without it: credits would wait, or be swept, by a policy that no longer holds.
CREATE TRIGGER chain_sweep_policies_owe_switched_deposit_credits AFTER UPDATE OF enabled ON public.chain_sweep_policies FOR EACH ROW WHEN ((old.enabled IS DISTINCT FROM new.enabled)) EXECUTE FUNCTION public.owe_credits_of_changed_sweep_policy();
COMMENT ON TRIGGER chain_sweep_policies_owe_switched_deposit_credits ON public.chain_sweep_policies IS
    'Rule: unswept_deposit_credits follows a change to a network''s sweep policy. Mechanism: kept total: AFTER '
    'UPDATE OF enabled row trigger, when ((old.enabled IS DISTINCT FROM new.enabled)), running '
    'owe_credits_of_changed_sweep_policy. Without it: credits would wait, or be swept, by a policy that no longer '
    'holds.';
