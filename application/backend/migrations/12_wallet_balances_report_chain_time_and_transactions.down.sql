BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 12 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 12.
--
-- THE EMPTINESS GUARD MOVES AGAIN, for the reason versions 9, 10 and 11 state:
-- it lives on the HEAD migration's down because golang-migrate runs downs
-- newest-first, so the head's down is the first statement of any rollback and
-- nothing below it is reachable without passing it. This migration moved the
-- head, so it carries its own copy; the copy left behind on 11 would not be
-- reached, because `migrate down 1` runs THIS file and stops.
--
-- Dropping two views destroys no evidence of its own -- a view holds no rows.
-- The guard is here because of what is BELOW it: every rollback of the money
-- schema now starts in this file, and a head that waves one through unguarded
-- disarms the fence for versions 11 down to 8.
--
-- THE LOCK MOVES WITH THE GUARD, as at versions 9, 10 and 11: the guard reads
-- every table to decide whether anything is at stake, and without the lock
-- already held a writer could commit between that read and the statements it
-- gates. Sessions first, always. See rollback_lock_order_test.go for the
-- enforcement.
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

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness  text := NULL;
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
        IF relation = 'projects' THEN
            -- The seeded default project is not evidence: version 8 created it,
            -- and version 8's down removes it. Any OTHER project row is an
            -- operator's.
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE id <> %L'
                '     OR metadata->>''provisioned_by'' IS DISTINCT FROM %L)',
                relation, '00000000-0000-0000-0000-000000000001',
                'migration:8_functions_triggers_views_constraints_grants') INTO occupied;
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
                  HINT = 'Rolling back removes the operator console''s only route to a '
                         'wallet balance, and below this every trigger, constraint and '
                         'view that enforces the money invariants. Export the data first, '
                         'or repair forward with a new migration above this one.';
    END IF;
END;
$evidence$;

-- No IF EXISTS on either drop: a rollback that reported success over an absent
-- view would hide a schema that is not the one this version installed.
DROP VIEW public.wallet_transactions;
DROP VIEW public.wallet_asset_balances;

-- Version 11's view, restored byte for byte from
-- 11_operator_console_reads_wallet_asset_balances.up.sql, and its grant, which
-- the DROP above took with it.
--
-- prove-reversible.sh does NOT check this body, though it looks as if it would.
-- Phase 4 runs down-one then up-one and diffs pg_dump, but up-one is THIS
-- migration, which drops and recreates the view — so whatever the body below
-- says is overwritten before the dump is taken. All phase 2 proves is that the
-- view EXISTS afterwards, because version 11's own down then drops it without
-- IF EXISTS. That was measured, not assumed: a body deliberately mutated here
-- passed all four phases.
--
-- TestVersionTwelvesDownRestoresVersionElevensViewVerbatim is the check that
-- actually reads it, comparing this block to version 11's file as text.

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

COMMIT;
