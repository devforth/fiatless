-- Rule: a webhook delivery keeps its identity, moves only along its lifecycle under a fenced claim, ends immutable,
--   and is deleted only 30 days after it ended.
-- Mechanism: re-check only, before the update or delete.
-- Without it: a delivery could be sent twice by two workers, or its record lost early.
CREATE OR REPLACE FUNCTION public.protect_webhook_delivery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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

COMMENT ON FUNCTION public.protect_webhook_delivery() IS
    'Rule: a webhook delivery keeps its identity, moves only along its lifecycle under a fenced claim, ends '
    'immutable, and is deleted only 30 days after it ended. Mechanism: re-check only, before the update or delete. '
    'Without it: a delivery could be sent twice by two workers, or its record lost early.';

REVOKE ALL ON FUNCTION public.protect_webhook_delivery() FROM PUBLIC;

-- Rule: a webhook delivery keeps its identity, moves only along its lifecycle under a fenced claim, ends immutable,
--   and is deleted only 30 days after it ended.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_webhook_delivery.
-- Without it: a delivery could be sent twice by two workers, or its record lost early.
CREATE OR REPLACE TRIGGER webhook_deliveries_identity_guard BEFORE DELETE OR UPDATE ON public.webhook_deliveries FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_delivery();
COMMENT ON TRIGGER webhook_deliveries_identity_guard ON public.webhook_deliveries IS
    'Rule: a webhook delivery keeps its identity, moves only along its lifecycle under a fenced claim, ends '
    'immutable, and is deleted only 30 days after it ended. Mechanism: re-check only: BEFORE DELETE or UPDATE row '
    'trigger running protect_webhook_delivery. Without it: a delivery could be sent twice by two workers, or its '
    'record lost early.';
