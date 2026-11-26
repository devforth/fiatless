BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Part of getPayout under payout_id and transaction_id, with the network's and the asset's codes beside their ids.
CREATE OR REPLACE FUNCTION public.withdrawal_event_payload(withdrawal public.withdrawals) RETURNS jsonb
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT jsonb_strip_nulls(jsonb_build_object(
        'payout_id', withdrawal.id::text,
        'external_id', withdrawal.external_id,
        'network_id', withdrawal.blockchain_id::text,
        'network', (SELECT chain.code FROM public.blockchains AS blockchain
                      JOIN public.chains AS chain ON chain.id = blockchain.chain_id
                     WHERE blockchain.id = withdrawal.blockchain_id),
        'asset_id', withdrawal.chain_asset_id::text,
        'asset', (SELECT coin.code FROM public.chain_assets AS asset
                    JOIN public.coins AS coin ON coin.id = asset.coin_id
                   WHERE asset.id = withdrawal.chain_asset_id),
        'amount', withdrawal.raw_amount,
        'status', withdrawal.status,
        'transaction_id', withdrawal.chain_transaction_id::text,
        'tx_hash', withdrawal.tx_hash,
        'failure', CASE WHEN withdrawal.failure_code IS NOT NULL THEN jsonb_build_object(
            'code', withdrawal.failure_code, 'message', withdrawal.failure_message) END
    ));
$$;

-- payout.<status>, but never for signing, which can go back to queued; spent attempts end in payout.failed.
CREATE OR REPLACE FUNCTION public.append_withdrawal_lifecycle_event() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF (TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status) OR NEW.status = 'signing' THEN
        RETURN NULL;
    END IF;

    -- The key names the status in its older spelling, so a status announced before keeps stopping a repeat.
    INSERT INTO public.outbox_events (
        id, deduplication_key, event_type, aggregate_type,
        aggregate_id, schema_version, payload, occurred_at, available_at,
        created_at
    ) VALUES (
        gen_random_uuid(),
        'withdrawal:' || NEW.id::text || ':withdrawal.' || NEW.status,
        'payout.' || NEW.status,
        'withdrawal',
        NEW.id::text,
        1,
        public.withdrawal_event_payload(NEW),
        NEW.updated_at,
        NEW.updated_at,
        clock_timestamp()
    )
    ON CONFLICT (deduplication_key) DO NOTHING;

    RETURN NULL;
END;
$$;

-- Version 134's body with one spelling of the spent-attempts code.
CREATE OR REPLACE FUNCTION public.hold_new_work_during_recovery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    claimed boolean;
    exhausted boolean := FALSE;
BEGIN
    IF TG_TABLE_NAME = 'withdrawals' THEN
        claimed := OLD.status = 'queued' AND NEW.status = 'signing';
        exhausted := NEW.status = 'failed' AND OLD.status <> 'failed' AND
                     COALESCE(NEW.failure_code, '') = 'attempts_exhausted';
    ELSIF TG_TABLE_NAME = 'deposit_wallets' THEN
        claimed := NEW.attempt_count > OLD.attempt_count;
    ELSE
        claimed := NEW.lease_fencing_token > OLD.lease_fencing_token;
    END IF;
    -- Nested, not ANDed: every other update of these rows reads nothing.
    IF NOT claimed AND NOT exhausted THEN
        RETURN NEW;
    END IF;
    IF NOT public.recovery_hold_open() THEN
        RETURN NEW;
    END IF;
    IF exhausted THEN
        RAISE EXCEPTION 'withdrawal % keeps its last attempt while a point-in-time recovery is open: recovery-match-payout settles it on a transfer that paid it, and its lane fails it once the recovery is accepted; run fiatless recovery-status',
            NEW.id
            USING ERRCODE = '55000';
    END IF;
    -- recovery-match-payout's own claim settles a payout the chain shows paid; it signs nothing.
    IF TG_TABLE_NAME = 'withdrawals' AND EXISTS (
        SELECT 1
          FROM public.recovery_outflow_decisions AS decision
          JOIN public.recovery_holds AS hold ON hold.id = decision.hold_id AND hold.accepted_at IS NULL
         WHERE decision.withdrawal_id = NEW.id) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% % waits while a point-in-time recovery is open: run fiatless recovery-status',
        TG_TABLE_NAME, NEW.id
        USING ERRCODE = '55000';
END;
$$;

COMMIT;
