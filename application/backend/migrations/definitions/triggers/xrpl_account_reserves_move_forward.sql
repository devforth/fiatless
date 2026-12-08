-- Rule: an XRPL account reserve observation is never deleted and never moves back to an older ledger.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_xrpl_account_reserve.
-- Without it: an older reserve could replace a newer one and let a payout spend the reserve.
CREATE TRIGGER xrpl_account_reserves_move_forward BEFORE DELETE OR UPDATE ON public.xrpl_account_reserves FOR EACH ROW EXECUTE FUNCTION public.protect_xrpl_account_reserve();
COMMENT ON TRIGGER xrpl_account_reserves_move_forward ON public.xrpl_account_reserves IS
    'Rule: an XRPL account reserve observation is never deleted and never moves back to an older ledger. Mechanism:'
    ' re-check only: BEFORE DELETE or UPDATE row trigger running protect_xrpl_account_reserve. Without it: an older'
    ' reserve could replace a newer one and let a payout spend the reserve.';
