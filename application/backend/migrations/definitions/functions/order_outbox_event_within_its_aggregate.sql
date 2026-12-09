-- Rule: an outbox event never occurs before an earlier event of its aggregate: it is moved a millisecond past the
--   latest one.
-- Mechanism: stamp: moves occurred_at before the insert.
-- Without it: a merchant could receive a payout's events out of order.
CREATE OR REPLACE FUNCTION public.order_outbox_event_within_its_aggregate() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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

COMMENT ON FUNCTION public.order_outbox_event_within_its_aggregate() IS
    'Rule: an outbox event never occurs before an earlier event of its aggregate: it is moved a millisecond past '
    'the latest one. Mechanism: stamp: moves occurred_at before the insert. Without it: a merchant could receive a '
    'payout''s events out of order.';

REVOKE ALL ON FUNCTION public.order_outbox_event_within_its_aggregate() FROM PUBLIC;

-- Rule: an outbox event never occurs before an earlier event of its aggregate: it is moved a millisecond past the
--   latest one.
-- Mechanism: stamp: BEFORE INSERT row trigger running order_outbox_event_within_its_aggregate.
-- Without it: a merchant could receive a payout's events out of order.
CREATE OR REPLACE TRIGGER outbox_events_ordered_within_their_aggregate BEFORE INSERT ON public.outbox_events FOR EACH ROW EXECUTE FUNCTION public.order_outbox_event_within_its_aggregate();
COMMENT ON TRIGGER outbox_events_ordered_within_their_aggregate ON public.outbox_events IS
    'Rule: an outbox event never occurs before an earlier event of its aggregate: it is moved a millisecond past '
    'the latest one. Mechanism: stamp: BEFORE INSERT row trigger running order_outbox_event_within_its_aggregate. '
    'Without it: a merchant could receive a payout''s events out of order.';
