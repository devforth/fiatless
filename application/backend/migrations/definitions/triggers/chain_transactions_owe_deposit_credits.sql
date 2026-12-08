-- Rule: unswept_deposit_credits follows a transaction whose state, confirmation time or network changes.
-- Mechanism: kept total: AFTER UPDATE OF state, confirmed_at, blockchain_id row trigger, when ((OLD.state,
--   OLD.confirmed_at, OLD.blockchain_id) IS DISTINCT FROM (NEW.state, NEW.confirmed_at, NEW.blockchain_id)),
--   running owe_credits_of_changed_transaction.
-- Without it: a credit would be swept by its transaction's old state.
CREATE TRIGGER chain_transactions_owe_deposit_credits
    AFTER UPDATE OF state, confirmed_at, blockchain_id ON public.chain_transactions
    FOR EACH ROW
    WHEN ((OLD.state, OLD.confirmed_at, OLD.blockchain_id) IS DISTINCT FROM (NEW.state, NEW.confirmed_at, NEW.blockchain_id))
    EXECUTE FUNCTION public.owe_credits_of_changed_transaction();
COMMENT ON TRIGGER chain_transactions_owe_deposit_credits ON public.chain_transactions IS
    'Rule: unswept_deposit_credits follows a transaction whose state, confirmation time or network changes. '
    'Mechanism: kept total: AFTER UPDATE OF state, confirmed_at, blockchain_id row trigger, when ((OLD.state, '
    'OLD.confirmed_at, OLD.blockchain_id) IS DISTINCT FROM (NEW.state, NEW.confirmed_at, NEW.blockchain_id)), '
    'running owe_credits_of_changed_transaction. Without it: a credit would be swept by its transaction''s old '
    'state.';
