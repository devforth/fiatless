-- Rule: a webhook delivery opens pending and unclaimed, for an outbox event that exists and an active endpoint.
-- Mechanism: re-check only, before the insert.
-- Without it: a delivery could go to a disabled endpoint or for an event that never happened.
CREATE OR REPLACE FUNCTION public.validate_new_webhook_delivery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    endpoint_status TEXT;
BEGIN
    IF NEW.status <> 'pending' OR NEW.attempt_count <> 0 OR
       NEW.next_attempt_at IS NULL OR NEW.lease_fencing_token <> 0 OR
       NEW.terminal_at IS NOT NULL THEN
        RAISE EXCEPTION 'new webhook delivery must start pending and unclaimed'
            USING ERRCODE = '23514';
    END IF;
    PERFORM 1
      FROM public.outbox_events WHERE id = NEW.outbox_event_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'webhook delivery must name an outbox event that exists'
            USING ERRCODE = '23514';
    END IF;
    SELECT status INTO endpoint_status
      FROM public.webhook_endpoints
     WHERE id = NEW.webhook_endpoint_id;
    IF NOT FOUND OR endpoint_status <> 'active' THEN
        RAISE EXCEPTION 'webhook delivery requires an active endpoint'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_webhook_delivery() IS
    'Rule: a webhook delivery opens pending and unclaimed, for an outbox event that exists and an active endpoint. '
    'Mechanism: re-check only, before the insert. Without it: a delivery could go to a disabled endpoint or for an '
    'event that never happened.';

REVOKE ALL ON FUNCTION public.validate_new_webhook_delivery() FROM PUBLIC;

-- Rule: a webhook delivery opens pending and unclaimed, for an outbox event that exists and an active endpoint.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_webhook_delivery.
-- Without it: a delivery could go to a disabled endpoint or for an event that never happened.
CREATE OR REPLACE TRIGGER webhook_deliveries_insert_guard BEFORE INSERT ON public.webhook_deliveries FOR EACH ROW EXECUTE FUNCTION public.validate_new_webhook_delivery();
COMMENT ON TRIGGER webhook_deliveries_insert_guard ON public.webhook_deliveries IS
    'Rule: a webhook delivery opens pending and unclaimed, for an outbox event that exists and an active endpoint. '
    'Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_webhook_delivery. Without it: a '
    'delivery could go to a disabled endpoint or for an event that never happened.';
