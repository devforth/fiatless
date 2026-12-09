-- Rule: an outbox event keeps its identity and payload, and once published never changes.
-- Mechanism: re-check only, before the update.
-- Without it: a webhook could tell a merchant something other than what happened.
CREATE OR REPLACE FUNCTION public.protect_outbox_event_identity() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF OLD.published_at IS NOT NULL THEN
        RAISE EXCEPTION 'published outbox events are immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.deduplication_key IS DISTINCT FROM OLD.deduplication_key OR
       NEW.event_type IS DISTINCT FROM OLD.event_type OR
       NEW.aggregate_type IS DISTINCT FROM OLD.aggregate_type OR
       NEW.aggregate_id IS DISTINCT FROM OLD.aggregate_id OR
       NEW.payload IS DISTINCT FROM OLD.payload OR
       NEW.occurred_at IS DISTINCT FROM OLD.occurred_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbox event identity and payload are immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_outbox_event_identity() IS
    'Rule: an outbox event keeps its identity and payload, and once published never changes. Mechanism: re-check '
    'only, before the update. Without it: a webhook could tell a merchant something other than what happened.';

REVOKE ALL ON FUNCTION public.protect_outbox_event_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_outbox_event_identity() TO fiatless_runtime;

-- Rule: an outbox event keeps its identity and payload, and once published never changes.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_outbox_event_identity.
-- Without it: a webhook could tell a merchant something other than what happened.
CREATE OR REPLACE TRIGGER outbox_events_identity_immutable BEFORE UPDATE ON public.outbox_events FOR EACH ROW EXECUTE FUNCTION public.protect_outbox_event_identity();
COMMENT ON TRIGGER outbox_events_identity_immutable ON public.outbox_events IS
    'Rule: an outbox event keeps its identity and payload, and once published never changes. Mechanism: re-check '
    'only: BEFORE UPDATE row trigger running protect_outbox_event_identity. Without it: a webhook could tell a '
    'merchant something other than what happened.';
