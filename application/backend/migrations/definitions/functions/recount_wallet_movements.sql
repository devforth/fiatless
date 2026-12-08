-- Rule: rebuilds the wallet movements of the given transactions from their effects.
-- Mechanism: kept total: the recount the movement triggers call; it locks the movement rows it replaces. It runs
--   with JIT and sequential scans off (definitions/README.md, Planner settings).
-- Without it: a wallet's movement list would drift from the chain.
CREATE OR REPLACE FUNCTION public.recount_wallet_movements(transaction_ids uuid[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM 1 FROM public.wallet_movements AS kept
      WHERE kept.chain_transaction_id = ANY (transaction_ids)
      ORDER BY kept.wallet_id, kept.chain_asset_id, kept.chain_transaction_id
        FOR UPDATE;
    WITH fresh AS (
        SELECT ours.id AS wallet_id, effect.chain_asset_id, event.chain_transaction_id, event.blockchain_id,
               COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
               max(event.event_time) AS event_time, max(event.block_position) AS block_position
          FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
         CROSS JOIN LATERAL (
               SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status, event.event_time,
                      event.block_position
                 FROM public.chain_events AS event WHERE event.chain_transaction_id = touched.id
               OFFSET 0) AS event
         CROSS JOIN LATERAL (
               SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, effect.amount, effect.kind
                 FROM public.chain_effects AS effect WHERE effect.event_id = event.id
               OFFSET 0) AS effect
         CROSS JOIN LATERAL (
               SELECT ours.id
                 FROM (SELECT ours.id, ours.address, ours.meta_id FROM public.wallets AS ours
                        WHERE ours.address = effect.address OR lower(ours.address) = effect.address
                       OFFSET 0) AS ours
                 JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
                 JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
                WHERE meta.blockchain_id = effect.blockchain_id
                  AND public.effect_address_spelling(runtime.namespace, ours.address) = effect.address
               OFFSET 0) AS ours
         WHERE effect.blockchain_id = event.blockchain_id AND effect.kind IN ('balance_delta', 'fee')
         GROUP BY 1, 2, 3, 4
    ), gone AS (
        DELETE FROM public.wallet_movements AS kept
         WHERE kept.chain_transaction_id = ANY (transaction_ids)
           AND NOT EXISTS (
               SELECT 1 FROM fresh
                WHERE fresh.wallet_id = kept.wallet_id AND fresh.chain_asset_id = kept.chain_asset_id
                  AND fresh.chain_transaction_id = kept.chain_transaction_id)
    )
    INSERT INTO public.wallet_movements AS kept (
        wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount, event_time, block_position)
    SELECT fresh.wallet_id, fresh.chain_asset_id, fresh.chain_transaction_id, fresh.blockchain_id, fresh.amount,
           fresh.event_time, fresh.block_position
      FROM fresh
     ORDER BY 1, 2, 3
    ON CONFLICT (wallet_id, chain_asset_id, chain_transaction_id) DO UPDATE
       SET blockchain_id = EXCLUDED.blockchain_id, amount = EXCLUDED.amount, event_time = EXCLUDED.event_time,
           block_position = EXCLUDED.block_position
     -- As text: a sum of the same value at another scale reads differently on the console.
     WHERE (kept.blockchain_id, kept.amount::text, kept.event_time, kept.block_position)
           IS DISTINCT FROM (EXCLUDED.blockchain_id, EXCLUDED.amount::text, EXCLUDED.event_time, EXCLUDED.block_position);
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_movements(transaction_ids uuid[]) IS
    'Rule: rebuilds the wallet movements of the given transactions from their effects. Mechanism: kept total: the '
    'recount the movement triggers call; it locks the movement rows it replaces. It runs with JIT and sequential '
    'scans off (definitions/README.md, Planner settings). Without it: a wallet''s movement list would drift from '
    'the chain.';

REVOKE ALL ON FUNCTION public.recount_wallet_movements(transaction_ids uuid[]) FROM PUBLIC;
GRANT ALL ON FUNCTION public.recount_wallet_movements(transaction_ids uuid[]) TO fiatless_runtime;
