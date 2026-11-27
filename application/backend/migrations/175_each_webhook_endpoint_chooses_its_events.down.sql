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

-- Rollback: version 174's catalog. A dropped column comes back last in its table, as ADD COLUMN puts it. The lock
-- and the evidence guard are the previous head's.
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

-- Version 137's definition.
CREATE OR REPLACE FUNCTION public.protect_webhook_delivery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.status IN ('delivered', 'failed', 'superseded') AND
           OLD.terminal_at < clock_timestamp() - interval '30 days' THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'a webhook delivery can be deleted only once it ended more than 30 days ago'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.outbox_event_id IS DISTINCT FROM OLD.outbox_event_id OR
       NEW.webhook_endpoint_id IS DISTINCT FROM OLD.webhook_endpoint_id OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.replay_generation IS DISTINCT FROM OLD.replay_generation OR
       NEW.replayed_from_delivery_id IS DISTINCT FROM OLD.replayed_from_delivery_id OR
       NEW.replay_requested_by IS DISTINCT FROM OLD.replay_requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'webhook delivery identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('delivered', 'failed', 'superseded') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal webhook deliveries are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'webhook delivery updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    -- A claim ends a superseded detection unsent; an older build put a lease that expired on its last attempt back
    -- to pending, where no claim reaches it.
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'pending' AND NEW.status IN ('delivering', 'superseded')) OR
        (OLD.status = 'delivering' AND
         NEW.status IN ('pending', 'delivered', 'failed')) OR
        (OLD.status = 'pending' AND NEW.status = 'failed' AND OLD.attempt_count >= OLD.max_attempts)
    ) THEN
        RAISE EXCEPTION 'invalid webhook delivery transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'superseded' AND OLD.status = 'pending' AND NOT EXISTS (
        SELECT 1 FROM public.outbox_events
         WHERE id = NEW.outbox_event_id AND event_type = 'transaction.detected'
    ) THEN
        RAISE EXCEPTION 'only a transaction.detected delivery can be superseded'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'pending' AND NEW.status = 'delivering' AND (
        NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
        NEW.attempt_count <> OLD.attempt_count + 1 OR
        NEW.last_attempt_at IS NULL
    ) THEN
        RAISE EXCEPTION 'webhook delivery claim must advance its fence and attempt exactly once'
            USING ERRCODE = '40001';
    END IF;
    IF (OLD.status = 'delivering' OR (OLD.status = 'pending' AND NEW.status IN ('failed', 'superseded'))) AND (
        NEW.lease_fencing_token <> OLD.lease_fencing_token OR
        NEW.attempt_count <> OLD.attempt_count
    ) THEN
        RAISE EXCEPTION 'webhook delivery result cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE INDEX idx_webhook_deliveries_exhausted ON public.webhook_deliveries (id)
    WHERE status = 'pending' AND attempt_count >= max_attempts;

-- The baseline's definition.
CREATE OR REPLACE FUNCTION public.enforce_webhook_endpoint_quota() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    -- Kept in step with maxWebhookEndpointsPerProject in
    -- internal/repositories/webhook_endpoints.go, where it is only a log
    -- message. This value is the authority.
    quota CONSTANT INTEGER := 20;
    active_count BIGINT;
BEGIN
    IF NEW.status <> 'active' THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(
        hashtextextended('fiatless:webhook_endpoint_quota', 0)
    );
    SELECT count(*) INTO active_count
      FROM public.webhook_endpoints
     WHERE status = 'active';
    IF active_count >= quota THEN
        RAISE EXCEPTION
            'there are already % active webhook endpoints (quota %)',
            active_count, quota
            USING ERRCODE = '54000';
    END IF;
    RETURN NEW;
END;
$$;

DROP INDEX public.uq_webhook_endpoints_active_url;
ALTER TABLE ONLY public.webhook_endpoints
    ADD CONSTRAINT uq_webhook_endpoints_url UNIQUE (url);

ALTER TABLE public.webhook_endpoints
    ADD COLUMN disabled_reason_code character varying(100),
    ADD COLUMN transaction_detected boolean DEFAULT true NOT NULL,
    ADD CONSTRAINT ck_webhook_endpoints_disabled CHECK (((((status)::text = 'active'::text) AND (disabled_reason_code IS NULL)) OR (((status)::text = 'disabled'::text) AND (disabled_reason_code IS NOT NULL) AND (btrim((disabled_reason_code)::text) <> ''::text)))),
    DROP CONSTRAINT ck_webhook_endpoints_events,
    DROP COLUMN events;

COMMIT;
