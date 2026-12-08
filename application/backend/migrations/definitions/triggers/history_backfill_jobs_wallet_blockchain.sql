-- Rule: a history backfill job's wallet belongs to its network.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE OF wallet_id, blockchain_id row trigger running
--   validate_history_backfill_wallet_blockchain.
-- Without it: a history walk could read one network's address on another.
CREATE TRIGGER history_backfill_jobs_wallet_blockchain BEFORE INSERT OR UPDATE OF wallet_id, blockchain_id ON public.history_backfill_jobs FOR EACH ROW EXECUTE FUNCTION public.validate_history_backfill_wallet_blockchain();
COMMENT ON TRIGGER history_backfill_jobs_wallet_blockchain ON public.history_backfill_jobs IS
    'Rule: a history backfill job''s wallet belongs to its network. Mechanism: re-check only: BEFORE INSERT or '
    'UPDATE OF wallet_id, blockchain_id row trigger running validate_history_backfill_wallet_blockchain. Without '
    'it: a history walk could read one network''s address on another.';
