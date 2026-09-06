BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 12 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 12 — the wallet page reports chain time, counts transactions, and can
-- list them. Two defects the owner found by reading the screen, plus the view
-- the fix for the second one needs.
--
-- last_confirmed_at was max(chain_transactions.confirmed_at), which is when the
-- confirmation worker stamped the row and not when anything happened on chain.
-- On the owner's stack every transaction of both wallets carries a block time of
-- 2026-03-26 06:27 and a confirmed_at inside one two-minute window on
-- 2026-09-02, when the worker caught up on 178 rows at once. The page therefore
-- reported activity 160 days after it happened. chain_events.event_time is the
-- block's own timestamp, so last_activity_at reads that instead. The name
-- changes with the meaning: a column still called last_confirmed_at holding a
-- block time is the same defect with better data behind it.
--
-- effect_count counted chain_effects rows. That is this schema's vocabulary, not
-- an operator's — the owner asked what it meant — and it is not even a count of
-- anything visible on an explorer, because a transfer and its fee are two
-- effects of one transaction. count(DISTINCT chain_tx.id) answers the question
-- being asked: 80 for the owner's treasury where effect_count said 95.
--
-- Both counts keep version 11's exclusion of reverted transactions, and the
-- FILTER on last_activity_at is what stops a reverted transaction from setting
-- the wallet's last activity to a block that undid itself.
--
-- The column set shrinks, so this is DROP + CREATE rather than CREATE OR
-- REPLACE, and the GRANT is reissued because dropping the view dropped it too.
-- Everything else below is version 11's view unchanged.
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
          asset.standard, asset.decimals, coin.symbol, token.symbol, coin.name,
          token.name, coin.logo_url, token.logo_url;

GRANT SELECT ON TABLE public.wallet_asset_balances TO fiatless_admin;

-- The list behind the count. transaction_count is clickable, and this is what
-- the click opens: one row per wallet, asset and transaction, carrying the
-- signed amount that wallet gained or lost in that transaction for that asset.
--
-- It is a second view rather than more columns on the first because the two
-- answer different questions at different cardinalities — one row per wallet
-- and asset there, one row per transaction here — and because the console
-- filters this one by wallet_id and chain_asset_id, which are the balance row's
-- own key. Those two names are the console's contract; renaming either breaks
-- the click without breaking anything here.
--
-- The text id exists because AdminForth requires one unique key per row and no
-- column has that shape: a transaction appears once per wallet and asset, so
-- chain_transaction_id repeats. Composing it in SQL keeps the console from
-- inventing a key of its own.
--
-- SUM over the same kinds the balance view sums ('balance_delta' and 'fee')
-- makes wallet_amount the exact per-transaction decomposition of
-- confirmed_amount plus pending_amount: a transfer and its fee collapse into
-- the one signed number an operator can reconcile against an explorer. The
-- address predicate folds case only under 'eip155' for the reason version 11
-- states — folding a base58 address matches nothing and reports a funded wallet
-- as empty.
--
-- No state filter: an operator opening a transaction list needs to see the
-- reverted and the unconfirmed ones too, which is why state and the
-- confirmation counters are columns here rather than a WHERE clause.
--
-- The confirmation snapshot is carried WHOLE -- current, required, remaining,
-- progress_percent, mode, current_phase, target_phase and scanner_stale --
-- because the console renders it with the shared ConfirmationProgress
-- component, the same one the canonical transactions screen uses, and that
-- component reads all eight. A count-mode row degrades quietly without them
-- (a bare "5 / 19", no percentage); a phase-mode row, which is how Bitcoin and
-- XRPL express finality, renders the words "Phase unavailable". They are
-- per-transaction and chain_tx.id is already in the GROUP BY, so they are
-- functionally dependent and cost nothing but the column list.
CREATE VIEW public.wallet_transactions AS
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
    SUM(effect.amount)          AS wallet_amount,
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

GRANT SELECT ON TABLE public.wallet_transactions TO fiatless_admin;

-- The GRANTs are statements of intent; this is the check that makes them facts
-- before the transaction commits. The second half is version 11's point,
-- restated because this migration widened what the console can read: two views
-- now, and still not one of the tables underneath them, whether the privilege
-- would arrive from this file, an operator's earlier GRANT, or a role
-- membership.
DO $proof$
DECLARE
    relation text;
BEGIN
    FOREACH relation IN ARRAY ARRAY[
        'public.wallet_asset_balances', 'public.wallet_transactions'
    ] LOOP
        IF NOT has_table_privilege('fiatless_admin', relation, 'SELECT') THEN
            RAISE EXCEPTION 'fiatless_admin cannot SELECT %', relation
                USING ERRCODE = '42501';
        END IF;
    END LOOP;

    -- chain_transactions is NOT on this list and must not be: the console has
    -- held SELECT on it since the baseline, and adding it here would make this
    -- migration refuse to install on every existing database. The four below are
    -- the ones version 11 closed.
    FOREACH relation IN ARRAY ARRAY[
        'public.chain_effects', 'public.chain_events',
        'public.chain_assets', 'public.chain_runtime_identities'
    ] LOOP
        IF has_table_privilege('fiatless_admin', relation, 'SELECT') THEN
            RAISE EXCEPTION
                'fiatless_admin can SELECT %; the views exist so the console never reads '
                'the raw money tables, and that boundary is now open', relation
                USING ERRCODE = '42501';
        END IF;
    END LOOP;
END;
$proof$;

COMMIT;
