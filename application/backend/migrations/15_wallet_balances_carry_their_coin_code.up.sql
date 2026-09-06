BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 15 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 15 — the balance view states which coin each row is, so a balance can
-- be joined to a market rate.
--
-- The console values a wallet in USD by pairing each balance with the USD
-- reference rate for its coin. The rates API is keyed by coins.code. This view
-- exposed `symbol` and no code at all, so the only available join was on the
-- display symbol — and a symbol is not a key: two coins may ship the same one
-- (every chain's wrapped USDT reads "USDT"; a testnet coin and its mainnet
-- twin read alike by design), and coins.symbol carries no uniqueness
-- constraint. Matching on it would value a balance at another asset's price
-- and report the result as a number, which is worse than reporting nothing.
--
-- chain_assets.coin_id is NOT NULL, so every row of this view has a coin and
-- coin_code is never NULL in practice. The LEFT JOIN stays a LEFT JOIN because
-- version 11 wrote it that way and this migration is adding a column, not
-- re-deciding the join.
--
-- A column is ADDED, so this is DROP + CREATE rather than CREATE OR REPLACE
-- (CREATE OR REPLACE VIEW may append columns but not reorder them, and
-- coin_code belongs beside the other identity columns, not after the amounts).
-- Dropping the view drops its grant, so the GRANT is reissued below.
-- Everything else is version 12's view unchanged.
DROP VIEW public.wallet_asset_balances;

CREATE VIEW public.wallet_asset_balances AS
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
          AND chain_tx.state = 'confirmed'), 0)          AS confirmed_amount,
    COALESCE(SUM(effect.amount) FILTER (
        WHERE event.status = 'canonical'
          AND chain_tx.state IN ('detected', 'confirming')), 0) AS pending_amount,
    count(DISTINCT chain_tx.id) FILTER (WHERE chain_tx.state <> 'reverted') AS transaction_count,
    max(event.event_time) FILTER (WHERE chain_tx.state <> 'reverted')       AS last_activity_at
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
 GROUP BY wallet.id, wallet.address, meta.blockchain_id, asset.id, asset.asset_key,
          asset.standard, asset.decimals, coin.code, coin.symbol, token.symbol, coin.name,
          token.name, coin.logo_url, token.logo_url;

GRANT SELECT ON TABLE public.wallet_asset_balances TO fiatless_admin;

-- The GRANT above is a statement of intent; this is the check that makes it a
-- fact before the transaction commits. Dropping a view takes its privileges
-- with it, and a migration that recreated the view but lost the grant would
-- leave the console reporting "Balances are unavailable" on every wallet with
-- nothing in the schema to say why.
--
-- Only the positive half of version 12's proof is restated. The negative half —
-- that fiatless_admin still cannot read chain_effects and friends — is
-- unchanged by this migration and is pinned by version 12's own up and by
-- TestDatabaseRoleBoundaryOwnsSchemaAndHasSafeRoleDefaults.
DO $proof$
BEGIN
    IF NOT has_table_privilege('fiatless_admin', 'public.wallet_asset_balances', 'SELECT') THEN
        RAISE EXCEPTION 'fiatless_admin cannot SELECT public.wallet_asset_balances'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
