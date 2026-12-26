-- Rule: lists each unreadable transaction a scanner or a history walk asks for now: one no person skipped, or one
--   proven ours since.
-- Mechanism: read only: the console reads it, and the Skip door refuses a transaction it does not list or calls ours.
-- Without it: a person could skip a transaction nothing waits for, or not see why the scanner stands on a skipped one.
CREATE OR REPLACE VIEW public.unreadable_transactions_waiting AS
SELECT unread.blockchain_id, unread.block_position, unread.block_hash, unread.tx_hash, unread.ours
  FROM public.unreadable_transactions_judged AS unread
  JOIN public.chain_sync_checkpoints AS point
    ON point.blockchain_id = unread.blockchain_id AND point.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
 WHERE (unread.skip_audit_event_id IS NULL OR unread.ours)
   -- A reorg leaves a named block behind: of a position's blocks only the one asked for last is still read.
   AND NOT EXISTS (SELECT 1 FROM public.unreadable_transactions AS later
                    WHERE later.blockchain_id = unread.blockchain_id AND later.block_position = unread.block_position
                      AND later.block_hash <> unread.block_hash AND later.asked_at > unread.asked_at)
   -- Ahead of the scanner too: a cheap read takes a range whole, so it stands at the range's start.
   AND ((unread.block_position >= point.next_position AND point.last_error IS NOT NULL AND point.halted_at IS NULL)
        -- A block the scanner read, which a history walk cannot read again; a walk asks again within five minutes.
        OR (unread.block_position < point.next_position AND unread.asked_at > now() - interval '10 minutes'
            AND EXISTS (SELECT 1 FROM public.history_backfill_jobs AS walk
                         WHERE walk.blockchain_id = unread.blockchain_id AND walk.status IN ('pending', 'running')
                           AND walk.last_error LIKE '%history_tron_contract_unreadable%')));

GRANT SELECT ON TABLE public.unreadable_transactions_waiting TO fiatless_runtime, fiatless_admin;
