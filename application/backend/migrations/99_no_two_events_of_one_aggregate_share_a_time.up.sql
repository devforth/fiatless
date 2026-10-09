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

-- One transaction stamps its events with one time: a tie reads a microsecond after the event written before it.
CREATE FUNCTION public.order_outbox_event_within_its_aggregate() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    WHILE EXISTS (
        SELECT 1 FROM public.outbox_events AS written
         WHERE written.aggregate_type = NEW.aggregate_type
           AND written.aggregate_id = NEW.aggregate_id
           AND written.occurred_at = NEW.occurred_at
    ) LOOP
        NEW.occurred_at := NEW.occurred_at + interval '1 microsecond';
    END LOOP;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.order_outbox_event_within_its_aggregate() OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.order_outbox_event_within_its_aggregate() FROM PUBLIC;

CREATE TRIGGER outbox_events_ordered_within_their_aggregate BEFORE INSERT ON public.outbox_events
    FOR EACH ROW EXECUTE FUNCTION public.order_outbox_event_within_its_aggregate();

COMMIT;
