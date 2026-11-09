BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: wallet_asset_balances as version 82 had it and wallet_transactions as version 54 had it. The lock and
-- the evidence guard are the previous head's.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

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
    COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
    COALESCE(coin.name, token.name, asset.asset_key)     AS asset_name,
    COALESCE(coin.logo_url, token.logo_url)              AS logo_url,
    COALESCE(SUM(effect.amount) FILTER (
        WHERE event.status = 'canonical'
          AND event.finality IN ('confirmed', 'finalized')
          AND chain_tx.state = 'confirmed'), 0)
      + COALESCE((
        SELECT sum(gap.delta)
          FROM public.deposit_gap_incidents AS gap
          JOIN public.deposit_wallets AS credited ON credited.id = gap.deposit_wallet_id
         WHERE credited.wallet_id = wallet.id AND gap.chain_asset_id = asset.id
           AND gap.status = 'credited'), 0)              AS confirmed_amount,
    COALESCE(SUM(effect.amount) FILTER (
        WHERE event.status = 'canonical'
          AND chain_tx.state IN ('detected', 'confirming')), 0) AS pending_amount,
    count(DISTINCT chain_tx.id) FILTER (WHERE chain_tx.state <> 'reverted') AS transaction_count,
    max(event.event_time) FILTER (WHERE chain_tx.state <> 'reverted')       AS last_activity_at,
    history.status                                       AS history_sync_status,
    COALESCE(history.status = 'completed', false)        AS history_complete
  FROM public.wallets AS wallet
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  LEFT JOIN public.deposit_wallets AS deposit
    ON deposit.id = wallet.id AND deposit.wallet_id = wallet.id
   AND deposit.blockchain_id = meta.blockchain_id
  CROSS JOIN LATERAL (
    SELECT CASE WHEN deposit.id IS NOT NULL THEN deposit.history_sync_status
                WHEN wallet.address = meta.main_wallet THEN meta.history_sync_status
           END AS status
  ) AS history
  JOIN public.chain_effects AS effect
    ON effect.blockchain_id = meta.blockchain_id
   AND CASE WHEN runtime.namespace = 'eip155'
            THEN lower(effect.address) = lower(wallet.address)
            ELSE effect.address = wallet.address END
  JOIN public.chain_events AS event
    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
  JOIN public.chain_transactions AS chain_tx
    ON chain_tx.id = event.chain_transaction_id AND chain_tx.blockchain_id = event.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = effect.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE effect.kind IN ('balance_delta', 'fee')
 GROUP BY wallet.id, wallet.address, meta.blockchain_id, asset.id, asset.asset_key,
          asset.standard, asset.decimals, coin.code, coin.symbol, token.symbol, coin.name,
          token.name, coin.logo_url, token.logo_url, history.status
UNION ALL
SELECT wallet.id, wallet.address, meta.blockchain_id, asset.id, asset.asset_key, asset.standard, asset.decimals,
       coin.code, COALESCE(coin.symbol, token.symbol, asset.asset_key), COALESCE(coin.name, token.name, asset.asset_key),
       COALESCE(coin.logo_url, token.logo_url), sum(gap.delta), 0, 0, NULL::timestamp with time zone,
       deposit.history_sync_status, deposit.history_sync_status = 'completed'
  FROM public.deposit_gap_incidents AS gap
  JOIN public.deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
  JOIN public.wallets AS wallet ON wallet.id = deposit.wallet_id
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = gap.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE gap.status = 'credited'
   AND NOT EXISTS (
       SELECT 1 FROM public.chain_effects AS effect
        WHERE effect.blockchain_id = meta.blockchain_id AND effect.chain_asset_id = asset.id
          AND effect.kind IN ('balance_delta', 'fee')
          AND CASE WHEN runtime.namespace = 'eip155'
                   THEN lower(effect.address) = lower(wallet.address)
                   ELSE effect.address = wallet.address END)
 GROUP BY wallet.id, wallet.address, meta.blockchain_id, asset.id, asset.asset_key, asset.standard, asset.decimals,
          coin.code, coin.symbol, token.symbol, coin.name, token.name, coin.logo_url, token.logo_url,
          deposit.history_sync_status;

CREATE OR REPLACE VIEW public.wallet_transactions AS
SELECT
    wallet.id::text || ':' || asset.id::text || ':' || chain_tx.id::text AS id,
    wallet.id            AS wallet_id,
    asset.id             AS chain_asset_id,
    chain_tx.id          AS chain_transaction_id,
    chain_tx.blockchain_id,
    chain_tx.tx_hash,
    chain_tx.state,
    chain_tx.current_confirmation_count,
    chain_tx.required_confirmation_count,
    chain_tx.remaining_confirmation_count,
    chain_tx.progress_percent,
    chain_tx.confirmation_mode,
    chain_tx.current_phase,
    chain_tx.target_phase,
    chain_tx.scanner_stale,
    chain_tx.sender_address,
    chain_tx.recipient_address,
    chain_tx.fee,
    chain_tx.confirmed_at,
    COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
    COALESCE(SUM(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS wallet_amount,
    max(event.event_time)       AS event_time,
    max(event.block_position)   AS block_position
  FROM public.wallets AS wallet
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.chain_effects AS effect
    ON effect.blockchain_id = meta.blockchain_id
   AND CASE WHEN runtime.namespace = 'eip155'
            THEN lower(effect.address) = lower(wallet.address)
            ELSE effect.address = wallet.address END
  JOIN public.chain_events AS event
    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
  JOIN public.chain_transactions AS chain_tx
    ON chain_tx.id = event.chain_transaction_id AND chain_tx.blockchain_id = event.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = effect.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE effect.kind IN ('balance_delta', 'fee')
 GROUP BY wallet.id, asset.id, chain_tx.id, chain_tx.blockchain_id, chain_tx.tx_hash,
          chain_tx.state, chain_tx.current_confirmation_count, chain_tx.required_confirmation_count,
          chain_tx.remaining_confirmation_count, chain_tx.progress_percent,
          chain_tx.confirmation_mode, chain_tx.current_phase, chain_tx.target_phase,
          chain_tx.scanner_stale, chain_tx.sender_address, chain_tx.recipient_address,
          chain_tx.fee, chain_tx.confirmed_at, coin.symbol, token.symbol, asset.asset_key;

COMMIT;
