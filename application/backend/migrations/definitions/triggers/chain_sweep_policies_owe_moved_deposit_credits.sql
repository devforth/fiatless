-- Rule: unswept_deposit_credits follows a change to a network's sweep policy.
-- Mechanism: kept total: AFTER UPDATE OF chain_asset_id row trigger, when ((old.chain_asset_id IS DISTINCT FROM
--   new.chain_asset_id)), running owe_credits_of_changed_sweep_policy.
-- Without it: credits would wait, or be swept, by a policy that no longer holds.
CREATE TRIGGER chain_sweep_policies_owe_moved_deposit_credits AFTER UPDATE OF chain_asset_id ON public.chain_sweep_policies FOR EACH ROW WHEN ((old.chain_asset_id IS DISTINCT FROM new.chain_asset_id)) EXECUTE FUNCTION public.owe_credits_of_changed_sweep_policy();
COMMENT ON TRIGGER chain_sweep_policies_owe_moved_deposit_credits ON public.chain_sweep_policies IS
    'Rule: unswept_deposit_credits follows a change to a network''s sweep policy. Mechanism: kept total: AFTER '
    'UPDATE OF chain_asset_id row trigger, when ((old.chain_asset_id IS DISTINCT FROM new.chain_asset_id)), running'
    ' owe_credits_of_changed_sweep_policy. Without it: credits would wait, or be swept, by a policy that no longer '
    'holds.';
