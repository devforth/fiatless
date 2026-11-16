-- One statement, outside any transaction, so the build never blocks the payout lanes' writes. A build that fails leaves
-- an invalid index of this name: drop it (DROP INDEX CONCURRENTLY) before the job runs again.
CREATE INDEX CONCURRENTLY idx_outbound_broadcast_attempts_withdrawal
    ON public.outbound_broadcast_attempts (withdrawal_id);
