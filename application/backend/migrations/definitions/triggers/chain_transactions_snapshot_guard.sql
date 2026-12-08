-- Rule: a chain transaction keeps its identity and confirmation policy snapshot, which is its network's effective
--   policy version, and a confirming or confirmed one points at a canonical inclusion block of its network.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE row trigger running validate_chain_transaction_snapshot.
-- Without it: a transaction could confirm under another network's policy, or by a block that is not canonical.
CREATE TRIGGER chain_transactions_snapshot_guard BEFORE INSERT OR UPDATE ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.validate_chain_transaction_snapshot();
COMMENT ON TRIGGER chain_transactions_snapshot_guard ON public.chain_transactions IS
    'Rule: a chain transaction keeps its identity and confirmation policy snapshot, which is its network''s '
    'effective policy version, and a confirming or confirmed one points at a canonical inclusion block of its '
    'network. Mechanism: re-check only: BEFORE INSERT or UPDATE row trigger running '
    'validate_chain_transaction_snapshot. Without it: a transaction could confirm under another network''s policy, '
    'or by a block that is not canonical.';
