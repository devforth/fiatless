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

-- NULL is every event type, one a later release adds included; a list is exactly those, never empty.
ALTER TABLE public.webhook_endpoints
    ADD COLUMN events text[],
    ADD CONSTRAINT ck_webhook_endpoints_events CHECK (((events IS NULL) OR ((cardinality(events) > 0) AND (array_position(events, NULL::text) IS NULL))));
COMMENT ON COLUMN public.webhook_endpoints.events IS 'The event types the endpoint receives; NULL for every type, a later one included.';

-- An endpoint that left out transaction.detected keeps every other type it received.
UPDATE public.webhook_endpoints
   SET events = ARRAY['wallet.deposit_credited', 'transaction.confirmed', 'transaction.reverted', 'payout.queued',
                      'payout.broadcast', 'payout.confirming', 'payout.confirmed', 'payout.failed',
                      'payout.reorg_detected', 'payout.reorg_resolved']
 WHERE NOT transaction_detected;

-- Status and updated_at say what happened; the audit row keeps who.
ALTER TABLE public.webhook_endpoints
    DROP CONSTRAINT ck_webhook_endpoints_disabled,
    DROP COLUMN disabled_reason_code,
    DROP COLUMN transaction_detected;

-- A disabled endpoint's URL may register a new endpoint; two active ones never share it.
ALTER TABLE public.webhook_endpoints DROP CONSTRAINT uq_webhook_endpoints_url;
CREATE UNIQUE INDEX uq_webhook_endpoints_active_url ON public.webhook_endpoints USING btree (url)
    WHERE ((status)::text = 'active'::text);

CREATE OR REPLACE FUNCTION public.enforce_webhook_endpoint_quota() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    -- Kept in step with maxWebhookEndpoints in internal/repositories/webhook_endpoints.go, which only words the
    -- refusal. This value is the authority.
    quota CONSTANT INTEGER := 50;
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
            USING ERRCODE = '54000', CONSTRAINT = 'webhook_endpoint_quota';
    END IF;
    RETURN NEW;
END;
$$;

-- No build leaves a delivery pending at its last attempt any more: a lease that expires on it dead-letters.
DROP INDEX public.idx_webhook_deliveries_exhausted;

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
    -- A claim ends a superseded detection unsent.
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'pending' AND NEW.status IN ('delivering', 'superseded')) OR
        (OLD.status = 'delivering' AND
         NEW.status IN ('pending', 'delivered', 'failed'))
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
    IF (OLD.status = 'delivering' OR (OLD.status = 'pending' AND NEW.status = 'superseded')) AND (
        NEW.lease_fencing_token <> OLD.lease_fencing_token OR
        NEW.attempt_count <> OLD.attempt_count
    ) THEN
        RAISE EXCEPTION 'webhook delivery result cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
