-- Rule: keeps each given wallet's last activity: the time of its newest movement whose transaction is not reverted.
-- Mechanism: kept total: the recount the activity triggers call. It makes each wallet's row, locks the rows in wallet
--   order, then reads the movements in a statement of its own, so a writer that waited for another's row sees what
--   that one committed. It runs with JIT and sequential scans off (definitions/README.md, Planner settings).
-- Without it: the console's Wallets list would sort by activity by reading every wallet's movements.
CREATE OR REPLACE FUNCTION public.recount_wallet_activity(wallet_ids uuid[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    IF cardinality(wallet_ids) = 0 THEN
        RETURN;
    END IF;
    -- A second writer of a wallet without a row waits here for the first's.
    INSERT INTO public.wallet_activity (wallet_id, blockchain_id)
    SELECT ours.id, meta.blockchain_id
      FROM public.wallets AS ours JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
     WHERE ours.id = ANY (wallet_ids)
     ORDER BY ours.id
        ON CONFLICT (wallet_id) DO NOTHING;
    -- Never a delete: a writer waiting for a deleted row would lose it.
    PERFORM 1 FROM public.wallet_activity AS kept
      WHERE kept.wallet_id = ANY (wallet_ids)
      ORDER BY kept.wallet_id
        FOR UPDATE;
    UPDATE public.wallet_activity AS kept
       SET blockchain_id = fresh.blockchain_id, last_activity_at = fresh.last_activity_at
      FROM (SELECT locked.wallet_id, meta.blockchain_id,
                   (SELECT movement.event_time FROM public.wallet_movements AS movement
                     WHERE movement.wallet_id = locked.wallet_id AND movement.event_time IS NOT NULL
                       AND EXISTS (SELECT 1 FROM public.chain_transactions AS chain_tx
                                    WHERE chain_tx.id = movement.chain_transaction_id AND chain_tx.state <> 'reverted')
                     ORDER BY movement.event_time DESC LIMIT 1) AS last_activity_at
              FROM public.wallet_activity AS locked
              JOIN public.wallets AS ours ON ours.id = locked.wallet_id
              JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
             WHERE locked.wallet_id = ANY (wallet_ids)) AS fresh
     WHERE kept.wallet_id = fresh.wallet_id
       AND (kept.blockchain_id, kept.last_activity_at) IS DISTINCT FROM (fresh.blockchain_id, fresh.last_activity_at);
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_activity(wallet_ids uuid[]) IS
    'Rule: keeps each given wallet''s last activity: the time of its newest movement whose transaction is not '
    'reverted. Mechanism: kept total: the recount the activity triggers call. It makes each wallet''s row, locks the '
    'rows in wallet order, then reads the movements in a statement of its own, so a writer that waited for another''s '
    'row sees what that one committed. It runs with JIT and sequential scans off (definitions/README.md, Planner '
    'settings). Without it: the console''s Wallets list would sort by activity by reading every wallet''s movements.';

REVOKE ALL ON FUNCTION public.recount_wallet_activity(wallet_ids uuid[]) FROM PUBLIC;
GRANT ALL ON FUNCTION public.recount_wallet_activity(wallet_ids uuid[]) TO fiatless_runtime;
