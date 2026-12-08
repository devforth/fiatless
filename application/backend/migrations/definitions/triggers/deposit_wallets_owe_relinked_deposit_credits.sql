-- Rule: unswept_deposit_credits follows a deposit wallet that appears, goes or changes.
-- Mechanism: kept total: AFTER UPDATE OF wallet_id row trigger, when ((old.wallet_id IS DISTINCT FROM
--   new.wallet_id)), running owe_credits_of_changed_deposit_wallet.
-- Without it: credits of a deposit wallet that changed would be swept by its old state.
CREATE TRIGGER deposit_wallets_owe_relinked_deposit_credits AFTER UPDATE OF wallet_id ON public.deposit_wallets FOR EACH ROW WHEN ((old.wallet_id IS DISTINCT FROM new.wallet_id)) EXECUTE FUNCTION public.owe_credits_of_changed_deposit_wallet();
COMMENT ON TRIGGER deposit_wallets_owe_relinked_deposit_credits ON public.deposit_wallets IS
    'Rule: unswept_deposit_credits follows a deposit wallet that appears, goes or changes. Mechanism: kept total: '
    'AFTER UPDATE OF wallet_id row trigger, when ((old.wallet_id IS DISTINCT FROM new.wallet_id)), running '
    'owe_credits_of_changed_deposit_wallet. Without it: credits of a deposit wallet that changed would be swept by '
    'its old state.';
