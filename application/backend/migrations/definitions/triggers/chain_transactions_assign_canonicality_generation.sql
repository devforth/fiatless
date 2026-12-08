-- Rule: a chain transaction's canonicality generation starts at zero and is the database's: it moves by one each
--   time the transaction becomes confirmed or reverted.
-- Mechanism: stamp: BEFORE INSERT or UPDATE OF state, canonicality_generation row trigger running
--   assign_chain_transaction_canonicality_generation.
-- Without it: a decision made on a transaction's old canonicality could not be told from one made on its new one.
CREATE TRIGGER chain_transactions_assign_canonicality_generation BEFORE INSERT OR UPDATE OF state, canonicality_generation ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.assign_chain_transaction_canonicality_generation();
COMMENT ON TRIGGER chain_transactions_assign_canonicality_generation ON public.chain_transactions IS
    'Rule: a chain transaction''s canonicality generation starts at zero and is the database''s: it moves by one '
    'each time the transaction becomes confirmed or reverted. Mechanism: stamp: BEFORE INSERT or UPDATE OF state, '
    'canonicality_generation row trigger running assign_chain_transaction_canonicality_generation. Without it: a '
    'decision made on a transaction''s old canonicality could not be told from one made on its new one.';
