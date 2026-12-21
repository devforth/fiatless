BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 212 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Each wallet's last activity: the time of its newest movement whose transaction is not reverted, NULL when none
-- counts. A row exists for each wallet that has moved; the console's Wallets list sorts by it instead of reading every
-- wallet's movements. The triggers of definitions/functions/recount_wallet_activity*.sql keep it.
CREATE TABLE public.wallet_activity (
    wallet_id uuid NOT NULL,
    -- The wallet's network, so a network's start-over removes its rows, the treasury's included.
    blockchain_id uuid NOT NULL,
    last_activity_at timestamptz,
    CONSTRAINT wallet_activity_pkey PRIMARY KEY (wallet_id),
    CONSTRAINT fk_wallet_activity_wallet FOREIGN KEY (wallet_id)
        REFERENCES public.wallets (id) ON UPDATE CASCADE ON DELETE CASCADE
);
COMMENT ON TABLE public.wallet_activity IS
    'Each wallet''s last activity: its newest movement''s time whose transaction is not reverted. Kept by the '
    'triggers on wallet_movements and chain_transactions; the console''s Wallets list sorts by it.';

-- The triggers run as the role that writes effects.
GRANT SELECT, INSERT, UPDATE ON public.wallet_activity TO fiatless_runtime;
GRANT SELECT ON public.wallet_activity TO fiatless_admin;

-- The history so far, as recount_wallet_activity computes it. Not locked: a movement an older release writes before
-- the triggers exist leaves its wallet's row stale until its next movement (operate/alerts/lanes.md rebuilds it).
INSERT INTO public.wallet_activity (wallet_id, blockchain_id, last_activity_at)
SELECT ours.id, meta.blockchain_id,
       (SELECT movement.event_time FROM public.wallet_movements AS movement
         WHERE movement.wallet_id = ours.id AND movement.event_time IS NOT NULL
           AND EXISTS (SELECT 1 FROM public.chain_transactions AS chain_tx
                        WHERE chain_tx.id = movement.chain_transaction_id AND chain_tx.state <> 'reverted')
         ORDER BY movement.event_time DESC LIMIT 1)
  FROM public.wallets AS ours JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
 WHERE EXISTS (SELECT 1 FROM public.wallet_movements AS moved WHERE moved.wallet_id = ours.id);
-- The list's first read joins every wallet to it: with no statistics yet the planner may merge two full scans.
ANALYZE public.wallet_activity;

COMMIT;
