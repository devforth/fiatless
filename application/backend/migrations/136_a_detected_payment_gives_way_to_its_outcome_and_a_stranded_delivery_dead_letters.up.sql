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

-- An endpoint may leave out transaction.detected; a dust storm then adds it no delivery.
ALTER TABLE public.webhook_endpoints ADD COLUMN transaction_detected boolean DEFAULT true NOT NULL;

-- A transaction.detected its payment's confirmation or revert overtook is never sent: superseded, final, not a dead letter.
ALTER TABLE public.webhook_deliveries
    DROP CONSTRAINT webhook_deliveries_status_check,
    ADD CONSTRAINT webhook_deliveries_status_check CHECK (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('delivering'::character varying)::text, ('delivered'::character varying)::text, ('failed'::character varying)::text, ('superseded'::character varying)::text]))),
    DROP CONSTRAINT ck_webhook_deliveries_result,
    ADD CONSTRAINT ck_webhook_deliveries_result CHECK (((((status)::text = 'delivered'::text) AND (delivered_at IS NOT NULL) AND (terminal_at IS NOT NULL) AND (last_status_code IS NOT NULL)) OR (((status)::text = ANY (ARRAY[('failed'::character varying)::text, ('superseded'::character varying)::text])) AND (delivered_at IS NULL) AND (terminal_at IS NOT NULL)) OR (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('delivering'::character varying)::text])) AND (delivered_at IS NULL) AND (terminal_at IS NULL))));

CREATE OR REPLACE FUNCTION public.protect_webhook_delivery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'webhook deliveries cannot be deleted'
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

-- Empty but for what an older build still running beside this one strands; the lane dead-letters what it holds.
CREATE INDEX idx_webhook_deliveries_exhausted ON public.webhook_deliveries (id)
    WHERE status = 'pending' AND attempt_count >= max_attempts;

-- What older builds stranded: dead-lettered, where replay and WebhookDeliveriesFailing reach it.
UPDATE public.webhook_deliveries
   SET status = 'failed', next_attempt_at = NULL, terminal_at = clock_timestamp(),
       last_error_code = COALESCE(last_error_code, 'delivery_lease_expired'), updated_at = clock_timestamp()
 WHERE status = 'pending' AND attempt_count >= max_attempts;

COMMIT;
