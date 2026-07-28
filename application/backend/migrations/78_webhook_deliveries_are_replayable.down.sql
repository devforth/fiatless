BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- Replays must be gone before the narrower identity can be restored; a project
-- that replayed anything would otherwise violate the recreated constraint. The
-- identity guard refuses every DELETE, so it comes off first and is recreated
-- at the end of this migration.
DROP TRIGGER IF EXISTS webhook_deliveries_identity_guard ON public.webhook_deliveries;
DELETE FROM public.webhook_deliveries WHERE replay_generation > 0;

ALTER TABLE public.webhook_deliveries
    DROP CONSTRAINT IF EXISTS uq_webhook_deliveries_event_endpoint_generation,
    ADD CONSTRAINT uq_webhook_deliveries_event_endpoint
        UNIQUE (outbox_event_id, webhook_endpoint_id);

DROP INDEX IF EXISTS idx_webhook_deliveries_project_page;

ALTER TABLE public.webhook_deliveries
    DROP CONSTRAINT IF EXISTS ck_webhook_deliveries_replay,
    DROP COLUMN IF EXISTS replay_requested_by,
    DROP COLUMN IF EXISTS replayed_from_delivery_id,
    DROP COLUMN IF EXISTS replay_generation;

CREATE OR REPLACE FUNCTION public.protect_webhook_delivery()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'webhook deliveries cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.outbox_event_id IS DISTINCT FROM OLD.outbox_event_id OR
       NEW.webhook_endpoint_id IS DISTINCT FROM OLD.webhook_endpoint_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'webhook delivery identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('delivered', 'failed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal webhook deliveries are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'webhook delivery updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'pending' AND NEW.status = 'delivering') OR
        (OLD.status = 'delivering' AND
         NEW.status IN ('pending', 'delivered', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid webhook delivery transition % -> %',
            OLD.status, NEW.status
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
    IF OLD.status = 'delivering' AND (
        NEW.lease_fencing_token <> OLD.lease_fencing_token OR
        NEW.attempt_count <> OLD.attempt_count
    ) THEN
        RAISE EXCEPTION 'webhook delivery result cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER webhook_deliveries_identity_guard
BEFORE UPDATE OR DELETE ON public.webhook_deliveries
FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_delivery();

COMMIT;
