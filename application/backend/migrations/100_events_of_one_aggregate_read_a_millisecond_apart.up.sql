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

-- A reader that keeps milliseconds sees an aggregate's events in write order: each is a millisecond past the last saved.
CREATE OR REPLACE FUNCTION public.order_outbox_event_within_its_aggregate() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    earliest timestamptz;
BEGIN
    SELECT max(written.occurred_at) + interval '1 millisecond' INTO earliest
      FROM public.outbox_events AS written
     WHERE written.aggregate_type = NEW.aggregate_type
       AND written.aggregate_id = NEW.aggregate_id;
    IF NEW.occurred_at < earliest THEN
        NEW.occurred_at := earliest;
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
