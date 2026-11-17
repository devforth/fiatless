-- One statement, outside any transaction, so the build never blocks the payout lanes' writes. A build that fails leaves
-- an invalid index of this name: drop it (DROP INDEX CONCURRENTLY) before the job runs again.
-- A transaction's payout found by its hash alone: by network and hash, statistics from a young network read every
-- intent of the network through the index of their bytes, once per transaction the confirmation lane reads.
CREATE INDEX CONCURRENTLY idx_signed_transaction_intents_tx_hash
    ON public.signed_transaction_intents (tx_hash);
