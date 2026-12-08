-- Rule: a deposit wallet requests only an asset of its network that is active for deposits.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_deposit_requested_asset_state.
-- Without it: a deposit could be credited in an asset the gateway does not accept there.
CREATE TRIGGER deposit_wallet_requested_assets_validate_state BEFORE INSERT ON public.deposit_wallet_requested_assets FOR EACH ROW EXECUTE FUNCTION public.validate_deposit_requested_asset_state();
COMMENT ON TRIGGER deposit_wallet_requested_assets_validate_state ON public.deposit_wallet_requested_assets IS
    'Rule: a deposit wallet requests only an asset of its network that is active for deposits. Mechanism: re-check '
    'only: BEFORE INSERT row trigger running validate_deposit_requested_asset_state. Without it: a deposit could be'
    ' credited in an asset the gateway does not accept there.';
