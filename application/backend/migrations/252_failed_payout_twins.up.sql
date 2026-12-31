-- By key, what the repeat hold asks for each queued payout: a failed one of the same asset, amount and destination. It
-- replaces the index of the network alone, whose readers it serves too: on statistics from before the rows both looked
-- one row long, and the planner took the other and read every failed payout for each.
DROP INDEX public.idx_withdrawals_failed;
CREATE INDEX idx_withdrawals_failed
    ON public.withdrawals (blockchain_id, chain_asset_id, amount, lower(destination_address))
    WHERE status = 'failed';
