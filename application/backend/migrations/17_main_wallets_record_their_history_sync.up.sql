BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 17 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 17 — a network's main wallet has a history of its own, and the
-- balance view says whether the history behind a balance is complete.
--
-- The owner read 37,909.756215 TRX on the Tron treasury where the chain holds
-- 5,625.913539. The treasury is wallet_meta.main_wallet, not a deposit wallet,
-- and only deposit wallets were ever enrolled in the history lane: the treasury's
-- ledger was exactly the transactions it shares with the one deposit wallet
-- (138 of its 538), and an incomplete ledger of a mostly outbound address sums
-- to a number far above the truth. The view then presented that sum with no
-- statement of what it covered.
--
-- Three changes, in one version because the last is what makes the first two
-- honest:
--
-- 1. wallet_meta carries the main wallet's history state, the same columns
--    deposit_wallets carries for a deposit wallet, with the same CHECKs. The
--    history lane enrolls the main wallet through the same activation plan a
--    deposit wallet gets (frozen boundary under the live checkpoint lock, the
--    manifest of the checkpoint's allowlist revision as its asset snapshot) and
--    moves this row through pending -> running -> completed | failed. Every
--    row starts at 'pending', which is what makes an upgraded deployment walk
--    its treasury on the next history cycle.
--
-- 2. history_backfill_jobs may belong to the main wallet: deposit_wallet_id and
--    project_id are NULL together (the treasury belongs to no project), and
--    the identity trigger admits exactly the index-0 wallet wallet_meta names.
--    history_backfill_job_assets.deposit_wallet_id follows; its foreign keys are
--    MATCH SIMPLE and are simply not checked for a NULL. The generation race
--    guard uq_history_backfill_job_generation keys on project_id, so a partial
--    unique index restores it for the rows that have none.
--
-- 3. wallet_asset_balances reports history_sync_status and history_complete:
--    a deposit wallet's own status, the main wallet's from wallet_meta, and
--    NULL / false for any other wallets row, whose history nothing tracks.
--    The console values a balance in USD only when the history behind it is
--    complete; a partial balance is shown, flagged, and left out of the total.

ALTER TABLE public.wallet_meta
    ADD COLUMN history_sync_status character varying(16) DEFAULT 'pending'::character varying NOT NULL,
    ADD COLUMN history_sync_failure_code character varying(100),
    ADD COLUMN history_sync_failure_message text,
    ADD COLUMN history_sync_failure_retryable boolean,
    ADD COLUMN history_sync_completed_at timestamp(6) with time zone,
    ADD COLUMN history_enrollment_attempts integer DEFAULT 0 NOT NULL,
    ADD COLUMN history_enrollment_error text,
    ADD COLUMN history_enrollment_error_at timestamp(6) with time zone;

-- deposit_wallets' four history CHECKs, restated column for column so the two
-- subjects are indistinguishable to the lane that moves them.
ALTER TABLE public.wallet_meta
    ADD CONSTRAINT wallet_meta_history_sync_status_check
        CHECK (history_sync_status IN ('pending', 'running', 'completed', 'failed')),
    ADD CONSTRAINT ck_wallet_meta_history_result CHECK (
        (history_sync_status = 'failed'
            AND history_sync_failure_code IS NOT NULL AND btrim(history_sync_failure_code) <> ''
            AND history_sync_failure_message IS NOT NULL AND btrim(history_sync_failure_message) <> ''
            AND history_sync_failure_retryable IS NOT NULL
            AND history_sync_completed_at IS NULL)
        OR (history_sync_status = 'completed'
            AND history_sync_failure_code IS NULL AND history_sync_failure_message IS NULL
            AND history_sync_failure_retryable IS NULL
            AND history_sync_completed_at IS NOT NULL)
        OR (history_sync_status IN ('pending', 'running')
            AND history_sync_failure_code IS NULL AND history_sync_failure_message IS NULL
            AND history_sync_failure_retryable IS NULL
            AND history_sync_completed_at IS NULL)),
    ADD CONSTRAINT ck_wallet_meta_history_enrollment_attempts
        CHECK (history_enrollment_attempts >= 0),
    ADD CONSTRAINT ck_wallet_meta_history_enrollment_error CHECK (
        (history_enrollment_error IS NULL AND history_enrollment_error_at IS NULL)
        OR (history_enrollment_error IS NOT NULL AND btrim(history_enrollment_error) <> ''
            AND history_enrollment_error_at IS NOT NULL));

ALTER TABLE public.history_backfill_jobs ALTER COLUMN project_id DROP NOT NULL;

-- Protocol 0 rows are the pre-canonical stream's and are never inserted again
-- (the trigger refuses them); they keep the project the column's NOT NULL used
-- to guarantee. A protocol 1 row is a deposit wallet's, with a project, or the
-- main wallet's, with neither.
ALTER TABLE public.history_backfill_jobs
    DROP CONSTRAINT ck_history_backfill_jobs_protocol,
    ADD CONSTRAINT ck_history_backfill_jobs_protocol CHECK (
        (job_protocol = 0 AND deposit_wallet_id IS NULL AND project_id IS NOT NULL)
        OR (job_protocol = 1
            AND frozen_upper_boundary IS NOT NULL AND boundary_captured_at IS NOT NULL
            AND ((deposit_wallet_id IS NOT NULL AND project_id IS NOT NULL)
                 OR (deposit_wallet_id IS NULL AND project_id IS NULL))));

ALTER TABLE public.history_backfill_job_assets ALTER COLUMN deposit_wallet_id DROP NOT NULL;

CREATE UNIQUE INDEX uq_history_backfill_main_wallet_generation
    ON public.history_backfill_jobs USING btree (wallet_id, provider, stream, generation)
    WHERE deposit_wallet_id IS NULL AND job_protocol = 1;

-- Version 8's function with one arm added. A canonical job without a deposit
-- wallet is the network's main wallet -- the index-0 derivation wallet_meta
-- names -- and nothing else: no other address without a deposit_wallets row is
-- one this deployment can vouch for the keys to.
CREATE OR REPLACE FUNCTION public.enforce_history_backfill_deposit_wallet_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' AND NEW.job_protocol <> 1 THEN
        RAISE EXCEPTION 'new history jobs must use canonical protocol 1'
            USING ERRCODE = '23514';
    END IF;
    IF TG_OP = 'UPDATE' AND (
        NEW.job_protocol IS DISTINCT FROM OLD.job_protocol OR
        NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id
    ) THEN
        RAISE EXCEPTION 'history job protocol and deposit ownership are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.job_protocol = 0 THEN
        RETURN NEW;
    END IF;
    IF NEW.deposit_wallet_id IS NULL THEN
        IF NOT EXISTS (
            SELECT 1
            FROM wallets w
            JOIN wallet_meta meta ON meta.id = w.meta_id
            WHERE w.id = NEW.wallet_id
              AND meta.blockchain_id = NEW.blockchain_id
              AND w.address = meta.main_wallet
              AND w."index" = 0
        ) THEN
            RAISE EXCEPTION 'history job without a deposit wallet must be the network main wallet'
                USING ERRCODE = '23503';
        END IF;
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM deposit_wallets deposit
        WHERE deposit.id = NEW.deposit_wallet_id
          AND deposit.project_id = NEW.project_id
          AND deposit.blockchain_id = NEW.blockchain_id
          AND deposit.wallet_id = NEW.wallet_id
          AND deposit.status = 'active'
    ) THEN
        RAISE EXCEPTION 'history job deposit wallet is not the active attached legacy wallet'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

-- Columns are ADDED, so this is DROP + CREATE as at version 15, and the GRANT
-- is reissued below. Everything but the two coverage columns and the joins that
-- feed them is version 15's view unchanged.
--
-- The deposit join is on the wallets row's primary key: allocation reserves the
-- wallets row under the deposit wallet's own id, so deposit.id = wallet.id and
-- deposit.wallet_id = wallet.id both hold for every activated deposit wallet and
-- the join cannot fan out. A reserved-but-unactivated row has wallet_id NULL and
-- falls through to "not tracked". The treasury is the row whose address is
-- wallet_meta.main_wallet, which is what the sweep planner already treats as
-- the treasury.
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
          token.name, coin.logo_url, token.logo_url, history.status;

GRANT SELECT ON TABLE public.wallet_asset_balances TO fiatless_admin;

-- Version 15's proof, restated: dropping a view takes its privileges with it.
DO $proof$
BEGIN
    IF NOT has_table_privilege('fiatless_admin', 'public.wallet_asset_balances', 'SELECT') THEN
        RAISE EXCEPTION 'fiatless_admin cannot SELECT public.wallet_asset_balances'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
