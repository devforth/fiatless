-- Rule: a chain transaction's known receipt outcome never changes.
-- Mechanism: re-check only: BEFORE UPDATE OF succeeded row trigger running
--   protect_chain_transaction_receipt_outcome.
-- Without it: a failed payout could later read as successful, or the reverse.
CREATE TRIGGER chain_transactions_receipt_outcome_guard BEFORE UPDATE OF succeeded ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.protect_chain_transaction_receipt_outcome();
COMMENT ON TRIGGER chain_transactions_receipt_outcome_guard ON public.chain_transactions IS
    'Rule: a chain transaction''s known receipt outcome never changes. Mechanism: re-check only: BEFORE UPDATE OF '
    'succeeded row trigger running protect_chain_transaction_receipt_outcome. Without it: a failed payout could '
    'later read as successful, or the reverse.';
