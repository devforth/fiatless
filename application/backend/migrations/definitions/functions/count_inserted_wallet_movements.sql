-- Rule: wallet_movements counts each new effect at a customer wallet's address.
-- Mechanism: kept total, per statement on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a wallet's movement list would miss new transfers.
CREATE OR REPLACE FUNCTION public.count_inserted_wallet_movements() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    INSERT INTO public.wallet_movements AS kept (
        wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount, event_time, block_position)
    SELECT ours.id, effect.chain_asset_id, event.chain_transaction_id, effect.blockchain_id,
           COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0),
           max(event.event_time), max(event.block_position)
      FROM inserted AS effect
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
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.event_time, event.block_position
             FROM public.chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id
       AND event.chain_transaction_id IS NOT NULL
     GROUP BY 1, 2, 3, 4
     ORDER BY 1, 2, 3
    ON CONFLICT (wallet_id, chain_asset_id, chain_transaction_id) DO UPDATE
       SET amount = kept.amount + EXCLUDED.amount,
           event_time = GREATEST(kept.event_time, EXCLUDED.event_time),
           block_position = GREATEST(kept.block_position, EXCLUDED.block_position);
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.count_inserted_wallet_movements() IS
    'Rule: wallet_movements counts each new effect at a customer wallet''s address. Mechanism: kept total, per '
    'statement on chain_effects. It runs with JIT and sequential scans off (definitions/README.md, Planner '
    'settings). Without it: a wallet''s movement list would miss new transfers.';

REVOKE ALL ON FUNCTION public.count_inserted_wallet_movements() FROM PUBLIC;

-- Rule: wallet_movements counts each new effect at a customer wallet's address.
-- Mechanism: kept total: AFTER INSERT statement trigger running count_inserted_wallet_movements.
-- Without it: a wallet's movement list would miss new transfers.
CREATE OR REPLACE TRIGGER chain_effects_count_wallet_movements AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.count_inserted_wallet_movements();
COMMENT ON TRIGGER chain_effects_count_wallet_movements ON public.chain_effects IS
    'Rule: wallet_movements counts each new effect at a customer wallet''s address. Mechanism: kept total: AFTER '
    'INSERT statement trigger running count_inserted_wallet_movements. Without it: a wallet''s movement list would '
    'miss new transfers.';
