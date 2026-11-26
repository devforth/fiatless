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

-- Rollback: payout events go back to version 115's data and version 39's types, and the recovery hold to version
-- 134's two spellings. The lock and the evidence guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.withdrawal_event_payload(withdrawal public.withdrawals) RETURNS jsonb
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT jsonb_strip_nulls(jsonb_build_object(
        'withdrawal_id', withdrawal.id::text,
        'external_id', withdrawal.external_id,
        'network_id', withdrawal.blockchain_id::text,
        'status', withdrawal.status,
        'transaction_id', withdrawal.chain_transaction_id::text,
        'tx_hash', withdrawal.tx_hash,
        'failure_code', withdrawal.failure_code,
        'amounts', jsonb_build_array(jsonb_build_object(
            'asset_id', withdrawal.chain_asset_id::text,
            'amount', withdrawal.raw_amount
        ))
    ));
$$;

CREATE OR REPLACE FUNCTION public.append_withdrawal_lifecycle_event() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    lifecycle_event TEXT;
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status THEN
        RETURN NULL;
    END IF;

    lifecycle_event := 'withdrawal.' || NEW.status;
    -- Both spellings of the code (the reaper's and the EVM unsigned-claim recovery's) mean the same.
    IF NEW.status = 'failed' AND NEW.failure_code IN (
        'attempts_exhausted', 'withdrawal_attempts_exhausted'
    ) THEN
        lifecycle_event := 'withdrawal.attempts_exhausted';
    END IF;

    INSERT INTO public.outbox_events (
        id, deduplication_key, event_type, aggregate_type,
        aggregate_id, schema_version, payload, occurred_at, available_at,
        created_at
    ) VALUES (
        gen_random_uuid(),
        'withdrawal:' || NEW.id::text || ':' || lifecycle_event,
        lifecycle_event,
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
                     COALESCE(NEW.failure_code, '') IN ('attempts_exhausted', 'withdrawal_attempts_exhausted');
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
