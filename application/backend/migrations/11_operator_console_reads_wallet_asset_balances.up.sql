BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 11 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 11 — the operator console may read per-asset wallet balances.
--
-- The console renders a wallet as id/address/created_at because fiatless_admin
-- holds SELECT on ~23 tables and on none of the four a balance needs:
-- chain_effects, chain_events, chain_assets, chain_runtime_identities. Widening
-- that role to the raw money tables to render a number is the wrong trade, and
-- restating the sum in the console's TypeScript would put a second, drifting
-- copy of a money formula outside PostgreSQL.
--
-- A view runs with its OWNER's privileges over the tables beneath it, so
-- granting SELECT on this one relation hands the console the aggregate and
-- nothing else. No table is altered and no other privilege is granted.
--
-- confirmed_amount is the projection loadConfirmedNativeAtomic builds a sweep
-- plan from (internal/evmsweep/native_balance_observation.go): canonical event
-- status, confirmed-or-finalized finality, transaction state 'confirmed', kinds
-- 'balance_delta' and 'fee'. Same filter, same answer, one definition.
--
-- The address predicate folds case only under namespace 'eip155', mirroring
-- ProtocolProfile.addressExpression. Folding a base58 address matches nothing
-- and reports a funded wallet as empty, which is the worst wrong answer here.
--
-- It matches on address rather than chain_effects.wallet_id because the
-- treasury's effects carry a NULL wallet_id; a wallet_id join reports the
-- treasury as empty.
CREATE VIEW public.wallet_asset_balances AS
SELECT
    wallet.id                          AS wallet_id,
    wallet.address                     AS address,
    meta.blockchain_id                 AS blockchain_id,
    asset.id                           AS chain_asset_id,
    asset.asset_key                    AS asset_key,
    asset.standard                     AS standard,
    asset.decimals                     AS decimals,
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
    count(*) FILTER (WHERE chain_tx.state <> 'reverted')  AS effect_count,
    max(chain_tx.confirmed_at) FILTER (WHERE chain_tx.state = 'confirmed') AS last_confirmed_at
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
          asset.standard, asset.decimals, coin.symbol, token.symbol, coin.name,
          token.name, coin.logo_url, token.logo_url;

GRANT SELECT ON TABLE public.wallet_asset_balances TO fiatless_admin;

-- The GRANT is a statement of intent; this is the check that makes it a fact
-- before the transaction commits. The second half is the point of the whole
-- migration: the console gets the aggregate and still cannot read the tables it
-- is computed from, whether the privilege would arrive from this file, an
-- operator's earlier GRANT, or a role membership.
DO $proof$
DECLARE
    relation text;
BEGIN
    IF NOT has_table_privilege('fiatless_admin', 'public.wallet_asset_balances', 'SELECT') THEN
        RAISE EXCEPTION 'fiatless_admin cannot SELECT public.wallet_asset_balances'
            USING ERRCODE = '42501';
    END IF;

    FOREACH relation IN ARRAY ARRAY[
        'public.chain_effects', 'public.chain_events',
        'public.chain_assets', 'public.chain_runtime_identities'
    ] LOOP
        IF has_table_privilege('fiatless_admin', relation, 'SELECT') THEN
            RAISE EXCEPTION
                'fiatless_admin can SELECT %; the view exists so the console never reads '
                'the raw money tables, and that boundary is now open', relation
                USING ERRCODE = '42501';
        END IF;
    END LOOP;
END;
$proof$;

COMMIT;
