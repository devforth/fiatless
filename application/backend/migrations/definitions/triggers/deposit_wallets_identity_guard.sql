-- Rule: a deposit wallet keeps its command identity, and once allocated its address identity.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_deposit_wallet_identity.
-- Without it: a deposit address could be moved to another merchant reference or customer.
CREATE TRIGGER deposit_wallets_identity_guard BEFORE UPDATE ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.protect_deposit_wallet_identity();
COMMENT ON TRIGGER deposit_wallets_identity_guard ON public.deposit_wallets IS
    'Rule: a deposit wallet keeps its command identity, and once allocated its address identity. Mechanism: '
    're-check only: BEFORE UPDATE row trigger running protect_deposit_wallet_identity. Without it: a deposit '
    'address could be moved to another merchant reference or customer.';
