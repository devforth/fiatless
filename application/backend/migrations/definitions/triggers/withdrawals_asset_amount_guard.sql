-- Rule: a payout's asset belongs to its network and is enabled for its kind (payouts and top-ups by the treasury,
--   sweeps by their policy), and its amount is exact in the asset's precision.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_withdrawal_asset_and_amount.
-- Without it: a payout could be accepted in an asset or amount the chain cannot carry.
CREATE TRIGGER withdrawals_asset_amount_guard BEFORE INSERT ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_asset_and_amount();
COMMENT ON TRIGGER withdrawals_asset_amount_guard ON public.withdrawals IS
    'Rule: a payout''s asset belongs to its network and is enabled for its kind (payouts and top-ups by the '
    'treasury, sweeps by their policy), and its amount is exact in the asset''s precision. Mechanism: re-check '
    'only: BEFORE INSERT row trigger running validate_withdrawal_asset_and_amount. Without it: a payout could be '
    'accepted in an asset or amount the chain cannot carry.';
