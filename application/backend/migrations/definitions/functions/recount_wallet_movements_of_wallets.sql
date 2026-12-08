-- Rule: rebuilds the movements of the given wallets from the effects at their addresses.
-- Mechanism: kept total: the recount the wallet triggers call. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a wallet's movement list would drift from the chain.
CREATE OR REPLACE FUNCTION public.recount_wallet_movements_of_wallets(wallet_ids uuid[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.wallet_movements AS kept WHERE kept.wallet_id = ANY (wallet_ids);
    INSERT INTO public.wallet_movements (
        wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount, event_time, block_position)
    SELECT ours.id, effect.chain_asset_id, event.chain_transaction_id, effect.blockchain_id,
           COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0),
           max(event.event_time), max(event.block_position)
      FROM public.wallets AS ours
      JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
      JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
      JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
     CROSS JOIN LATERAL (
           SELECT effect.event_id, effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.kind
             FROM public.chain_effects AS effect
            WHERE effect.chain_asset_id = asset.id
              AND effect.address = public.effect_address_spelling(runtime.namespace, ours.address)
           OFFSET 0) AS effect
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.event_time, event.block_position
             FROM public.chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE ours.id = ANY (wallet_ids) AND effect.kind IN ('balance_delta', 'fee')
       AND effect.blockchain_id = meta.blockchain_id AND event.blockchain_id = effect.blockchain_id
       AND event.chain_transaction_id IS NOT NULL
     GROUP BY 1, 2, 3, 4
     ORDER BY 1, 2, 3;
END;
$$;

COMMENT ON FUNCTION public.recount_wallet_movements_of_wallets(wallet_ids uuid[]) IS
    'Rule: rebuilds the movements of the given wallets from the effects at their addresses. Mechanism: kept total: '
    'the recount the wallet triggers call. It runs with JIT and sequential scans off (definitions/README.md, '
    'Planner settings). Without it: a wallet''s movement list would drift from the chain.';

REVOKE ALL ON FUNCTION public.recount_wallet_movements_of_wallets(wallet_ids uuid[]) FROM PUBLIC;
GRANT ALL ON FUNCTION public.recount_wallet_movements_of_wallets(wallet_ids uuid[]) TO fiatless_runtime;
