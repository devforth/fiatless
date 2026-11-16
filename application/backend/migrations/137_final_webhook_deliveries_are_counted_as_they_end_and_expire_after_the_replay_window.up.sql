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

-- No delivery ends between the count below and the trigger that keeps it.
LOCK TABLE public.webhook_deliveries IN SHARE ROW EXCLUSIVE MODE;

-- Failed and superseded deliveries, counted as they end: a scrape reads these instead of every delivery, and expiry
-- never lowers them. Delivered is not counted, which would cost every delivery a write. A slot per backend, so
-- replicas ending deliveries together rarely wait on one row.
CREATE TABLE public.webhook_delivery_totals (
    status character varying(16) NOT NULL,
    slot smallint NOT NULL,
    total bigint NOT NULL,
    CONSTRAINT webhook_delivery_totals_pkey PRIMARY KEY (status, slot),
    CONSTRAINT ck_webhook_delivery_totals_status CHECK (((status)::text = ANY (ARRAY['failed'::text, 'superseded'::text]))),
    CONSTRAINT ck_webhook_delivery_totals_slot CHECK (((slot >= 0) AND (slot < 16))),
    CONSTRAINT ck_webhook_delivery_totals_total CHECK ((total >= 0))
);

GRANT SELECT, INSERT, UPDATE ON public.webhook_delivery_totals TO fiatless_runtime;

-- One upsert per row: a repair that fails or supersedes many deliveries in one statement adds a row version each,
-- which later upserts in the same transaction walk, so it counts them itself with this trigger disabled.
CREATE FUNCTION public.count_ended_webhook_delivery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    INSERT INTO public.webhook_delivery_totals AS counted (status, slot, total)
    VALUES (NEW.status, pg_backend_pid() % 16, 1)
    ON CONFLICT (status, slot) DO UPDATE SET total = counted.total + 1;
    RETURN NULL;
END;
$$;

CREATE TRIGGER webhook_deliveries_ended_total AFTER UPDATE OF status ON public.webhook_deliveries
    FOR EACH ROW
    WHEN (((old.status)::text IS DISTINCT FROM (new.status)::text) AND ((new.status)::text = ANY (ARRAY['failed'::text, 'superseded'::text])))
    EXECUTE FUNCTION public.count_ended_webhook_delivery();

INSERT INTO public.webhook_delivery_totals (status, slot, total)
SELECT status, 0, count(*) FROM public.webhook_deliveries
 WHERE status IN ('failed', 'superseded')
 GROUP BY status;

-- Expiry reads the oldest ended deliveries first and skips one a replay still names.
CREATE INDEX idx_webhook_deliveries_ended ON public.webhook_deliveries USING btree (terminal_at)
    WHERE (terminal_at IS NOT NULL);
CREATE INDEX idx_webhook_deliveries_replayed_from ON public.webhook_deliveries USING btree (replayed_from_delivery_id)
    WHERE (replayed_from_delivery_id IS NOT NULL);

-- A delivery may be deleted once it ended more than 30 days ago, past the window a merchant has to replay it.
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

GRANT DELETE ON public.webhook_deliveries TO fiatless_runtime;

COMMIT;
