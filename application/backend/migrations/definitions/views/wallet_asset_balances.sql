-- Rule: answers each wallet's balance per asset of its network from its canonical confirmed effects, with its
--   history status.
-- Mechanism: read only: the console reads it.
-- Without it: the console would show balances the chain does not support.
CREATE OR REPLACE VIEW public.wallet_asset_balances AS
SELECT
    wallet.id                          AS wallet_id,
    wallet.address                     AS address,
    meta.blockchain_id                 AS blockchain_id,
    asset.id                           AS chain_asset_id,
    asset.asset_key                    AS asset_key,
    asset.standard                     AS standard,
    asset.decimals                     AS decimals,
    coin.code                          AS coin_code,
    coin.symbol::text     AS symbol,
    coin.name::text       AS asset_name,
    coin.logo_url                      AS logo_url,
    COALESCE(figure.confirmed_amount, 0) + COALESCE(gap.delta, 0) AS confirmed_amount,
    COALESCE(figure.pending_amount, 0)                   AS pending_amount,
    figure.transaction_count                             AS transaction_count,
    figure.last_activity_at                              AS last_activity_at,
    CASE WHEN figure.effects > 0 THEN history.status ELSE gap.history END AS history_sync_status,
    CASE WHEN figure.effects > 0 THEN COALESCE(history.status = 'completed', false)
         ELSE gap.history = 'completed' END              AS history_complete
  FROM public.wallets AS wallet
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  LEFT JOIN public.deposit_wallets AS deposit
    ON deposit.id = wallet.id AND deposit.wallet_id = wallet.id
   AND deposit.blockchain_id = meta.blockchain_id
  CROSS JOIN LATERAL (
    SELECT CASE WHEN deposit.id IS NOT NULL THEN deposit.history_sync_status
                WHEN wallet.derivation_index = 0 THEN meta.history_sync_status
           END AS status
  ) AS history
  JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
 CROSS JOIN LATERAL (
       SELECT count(*) AS effects,
              SUM(effect.amount) FILTER (
                  WHERE event.status = 'canonical'
                    AND event.finality IN ('confirmed', 'finalized')
                    AND chain_tx.state = 'confirmed') AS confirmed_amount,
              SUM(effect.amount) FILTER (
                  WHERE event.status = 'canonical'
                    AND chain_tx.state IN ('detected', 'confirming')) AS pending_amount,
              count(DISTINCT chain_tx.id) FILTER (WHERE chain_tx.state <> 'reverted') AS transaction_count,
              max(event.event_time) FILTER (WHERE chain_tx.state <> 'reverted')       AS last_activity_at
         FROM (SELECT effect.event_id, effect.amount, effect.kind, effect.blockchain_id
                 FROM public.chain_effects AS effect
                WHERE effect.chain_asset_id = asset.id
                  AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(wallet.address)
                                            ELSE wallet.address END
               OFFSET 0) AS effect
        CROSS JOIN LATERAL (
              SELECT event.status, event.finality, event.event_time, event.chain_transaction_id, event.blockchain_id
                FROM public.chain_events AS event WHERE event.id = effect.event_id
              OFFSET 0) AS event
        CROSS JOIN LATERAL (
              SELECT chain_tx.id, chain_tx.state, chain_tx.blockchain_id
                FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
              OFFSET 0) AS chain_tx
        WHERE effect.blockchain_id = meta.blockchain_id AND effect.kind IN ('balance_delta', 'fee')
          AND event.blockchain_id = effect.blockchain_id AND chain_tx.blockchain_id = event.blockchain_id
       ) AS figure
  CROSS JOIN LATERAL (
       SELECT sum(gap.delta) AS delta, max(credited.history_sync_status)::text AS history
         FROM public.deposit_gap_incidents AS gap
         JOIN public.deposit_wallets AS credited ON credited.id = gap.deposit_wallet_id
        WHERE credited.wallet_id = wallet.id AND gap.chain_asset_id = asset.id AND gap.status = 'credited'
       ) AS gap
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
 WHERE figure.effects > 0 OR gap.delta IS NOT NULL;

COMMENT ON VIEW public.wallet_asset_balances IS
    'Rule: answers each wallet''s balance per asset of its network from its canonical confirmed effects, with its '
    'history status. Mechanism: read only: the console reads it. Without it: the console would show balances the '
    'chain does not support.';

GRANT SELECT ON TABLE public.wallet_asset_balances TO fiatless_admin;
