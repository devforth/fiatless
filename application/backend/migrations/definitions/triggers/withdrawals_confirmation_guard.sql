-- Rule: a payout's hash is its linked transaction's, a confirmed payout's transaction is confirmed (successful on
--   EVM), and the transaction carries the role of the payout's kind.
-- Mechanism: re-check only: AFTER INSERT or UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id row
--   trigger, deferred to commit, running validate_withdrawal_confirmation_ledger_link.
-- Without it: a payout could read confirmed on a transaction that failed or is someone else's.
CREATE CONSTRAINT TRIGGER withdrawals_confirmation_guard AFTER INSERT OR UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_confirmation_ledger_link();
COMMENT ON TRIGGER withdrawals_confirmation_guard ON public.withdrawals IS
    'Rule: a payout''s hash is its linked transaction''s, a confirmed payout''s transaction is confirmed '
    '(successful on EVM), and the transaction carries the role of the payout''s kind. Mechanism: re-check only: '
    'AFTER INSERT or UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id row trigger, deferred to '
    'commit, running validate_withdrawal_confirmation_ledger_link. Without it: a payout could read confirmed on a '
    'transaction that failed or is someone else''s.';
