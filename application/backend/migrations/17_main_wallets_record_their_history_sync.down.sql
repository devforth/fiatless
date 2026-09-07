BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 17 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 17.
--
-- THE EMPTINESS GUARD MOVES AGAIN, for the reason versions 9 through 16 state:
-- it lives on the HEAD migration's down because golang-migrate runs downs
-- newest-first, so the head's down is the first statement of any rollback and
-- nothing below it is reachable without passing it. This migration moved the
-- head, so it carries its own copy forward; the copies left behind on 16 and
-- below stay where they are, because `migrate down 1` runs THIS file and stops.
--
-- Dropping wallet_meta's history columns DOES destroy evidence -- which main
-- wallets were walked, and which failed and why -- so here the fence is
-- guarding this file's own statements as well as everything below it.
--
-- THE LOCK MOVES WITH THE GUARD, as at versions 9 through 16: the guard reads
-- every table to decide whether anything is at stake, and without the lock
-- already held a writer could commit between that read and the statements it
-- gates. Sessions first, always. See rollback_lock_order_test.go.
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
-- The three tables this file rewrites, so the guard's reading of them below and
-- the ALTERs it gates see the same rows.
LOCK TABLE public.wallet_meta, public.history_backfill_jobs, public.history_backfill_job_assets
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
        IF relation = 'projects' THEN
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
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

DROP INDEX public.uq_history_backfill_main_wallet_generation;

-- No IF EXISTS: a rollback that reported success over an absent view would hide
-- a schema that is not the one this version installed.
DROP VIEW public.wallet_asset_balances;

-- Version 15's view, restored byte for byte from
-- 15_wallet_balances_carry_their_coin_code.up.sql, and its grant, which the
-- DROP above took with it.
--
-- prove-reversible.sh does NOT check this body, for the reason version 15's
-- down explains: phase 4's up-one is THIS migration, which drops and recreates
-- the view, so whatever the body below says is overwritten before the dump is
-- taken. The same blind spot covers the function and the CHECK restored
-- further down. TestVersionSeventeensDownRestoresWhatItReplacesVerbatim is the
-- check that actually reads all three, comparing them to the files that
-- installed them as text.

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

-- Version 8's trigger function, restored byte for byte from
-- 8_functions_triggers_views_constraints_grants.up.sql. CREATE OR REPLACE keeps
-- the owner and the ACL the baseline granted; the body is what changes back.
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

-- The emptiness fence above means a permitted rollback finds every table
-- empty, so SET NOT NULL never meets a row it would refuse.
ALTER TABLE public.history_backfill_job_assets ALTER COLUMN deposit_wallet_id SET NOT NULL;

-- Version 2's CHECK, restored byte for byte from
-- 2_canonical_chain_history_discovery.up.sql.
ALTER TABLE public.history_backfill_jobs
    DROP CONSTRAINT ck_history_backfill_jobs_protocol,
    ADD CONSTRAINT ck_history_backfill_jobs_protocol CHECK ((((job_protocol = 0) AND (deposit_wallet_id IS NULL)) OR ((job_protocol = 1) AND (deposit_wallet_id IS NOT NULL) AND (frozen_upper_boundary IS NOT NULL) AND (boundary_captured_at IS NOT NULL))));

ALTER TABLE public.history_backfill_jobs ALTER COLUMN project_id SET NOT NULL;

-- WHAT THIS ROLLBACK CANNOT PUT BACK. A dropped column takes its values with
-- it: which main wallets were walked, when each completed, and why any failed
-- are gone for good. The fence above is what keeps that from happening over
-- live evidence.
ALTER TABLE public.wallet_meta
    DROP CONSTRAINT ck_wallet_meta_history_result,
    DROP CONSTRAINT ck_wallet_meta_history_enrollment_error,
    DROP CONSTRAINT ck_wallet_meta_history_enrollment_attempts,
    DROP CONSTRAINT wallet_meta_history_sync_status_check,
    DROP COLUMN history_sync_status,
    DROP COLUMN history_sync_failure_code,
    DROP COLUMN history_sync_failure_message,
    DROP COLUMN history_sync_failure_retryable,
    DROP COLUMN history_sync_completed_at,
    DROP COLUMN history_enrollment_attempts,
    DROP COLUMN history_enrollment_error,
    DROP COLUMN history_enrollment_error_at;

COMMIT;
