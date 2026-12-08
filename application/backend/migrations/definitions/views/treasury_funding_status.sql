-- Rule: answers per network and asset whether the treasury's balance is counted, since when, or why not yet.
-- Mechanism: read only: the console and the funding checks read it.
-- Without it: an operator could not tell an uncounted treasury from an empty one.
CREATE OR REPLACE VIEW public.treasury_funding_status AS
SELECT meta.blockchain_id, asset.id AS chain_asset_id,
       (network.wallet_id IS NOT NULL AND gate.opened_at IS NOT NULL) AS counted,
       CASE WHEN network.wallet_id IS NOT NULL THEN gate.opened_at END AS counted_since,
       CASE
           WHEN network.wallet_id IS NULL THEN 'family_off'
           WHEN gate.opened_at IS NOT NULL THEN NULL
           WHEN network.namespace = 'eip155' THEN 'needs_count'
           WHEN network.history_sync_status <> 'completed' OR NOT EXISTS (
               SELECT 1
                 FROM public.history_backfill_jobs AS walk
                 JOIN public.history_backfill_job_assets AS snapshot
                   ON snapshot.history_backfill_job_id = walk.id
                WHERE walk.wallet_id = network.wallet_id AND walk.deposit_wallet_id IS NULL
                  AND walk.status = 'completed'
                  AND snapshot.chain_asset_id = asset.id) THEN 'history_incomplete'
           WHEN network.namespace = 'xrpl' AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_account_reserves AS reading
                 JOIN public.chain_assets AS xrp
                   ON xrp.blockchain_id = reading.blockchain_id AND xrp.standard = 'native'
                WHERE reading.blockchain_id = network.blockchain_id
                  AND reading.account_address = network.address
                  AND reading.xrp_balance_drops = (
                      SELECT COALESCE(sum(effect.amount), 0) * power(10::numeric, xrp.decimals)
                        FROM public.chain_effects AS effect
                        JOIN public.chain_events AS event
                          ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
                       WHERE effect.chain_asset_id = xrp.id
                         AND effect.address = reading.account_address
                         AND effect.kind IN ('balance_delta', 'fee')
                         AND event.status = 'canonical'
                         AND event.finality IN ('confirmed', 'finalized')
                         AND event.block_position <= reading.observed_ledger))
               
               AND NOT EXISTS (
               SELECT 1
                 FROM public.treasury_custody AS absent
                 JOIN public.chain_assets AS xrp
                   ON xrp.id = absent.chain_asset_id AND xrp.blockchain_id = absent.blockchain_id
                  AND xrp.standard = 'native'
                WHERE absent.blockchain_id = network.blockchain_id
                  AND absent.source = 'node' AND absent.treasury_balance = 0
                  AND (SELECT COALESCE(sum(effect.amount), 0)
                         FROM public.chain_effects AS effect
                         JOIN public.chain_events AS event
                           ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
                        WHERE effect.chain_asset_id = xrp.id
                          AND effect.address = network.address
                          AND effect.kind IN ('balance_delta', 'fee')
                          AND event.status = 'canonical'
                          AND event.finality IN ('confirmed', 'finalized')
                          AND event.block_position <= absent.position) = 0) THEN 'history_unproven'
           WHEN refusal.refused_at IS NOT NULL THEN 'over_the_cap'
           ELSE 'catching_up'
       END AS reason
  FROM public.wallet_meta AS meta
  JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
  LEFT JOIN public.treasury_funding_networks AS network ON network.meta_id = meta.id
  LEFT JOIN public.treasury_funding_gates AS gate
    ON gate.blockchain_id = asset.blockchain_id AND gate.chain_asset_id = asset.id
  LEFT JOIN public.treasury_funding_refusals AS refusal
    ON refusal.blockchain_id = asset.blockchain_id AND refusal.chain_asset_id = asset.id;

COMMENT ON VIEW public.treasury_funding_status IS
    'Rule: answers per network and asset whether the treasury''s balance is counted, since when, or why not yet. '
    'Mechanism: read only: the console and the funding checks read it. Without it: an operator could not tell an '
    'uncounted treasury from an empty one.';

GRANT SELECT ON TABLE public.treasury_funding_status TO fiatless_runtime;
GRANT SELECT ON TABLE public.treasury_funding_status TO fiatless_admin;
