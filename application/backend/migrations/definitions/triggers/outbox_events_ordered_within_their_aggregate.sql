-- Rule: an outbox event never occurs before an earlier event of its aggregate: it is moved a millisecond past the
--   latest one.
-- Mechanism: stamp: BEFORE INSERT row trigger running order_outbox_event_within_its_aggregate.
-- Without it: a merchant could receive a payout's events out of order.
CREATE TRIGGER outbox_events_ordered_within_their_aggregate BEFORE INSERT ON public.outbox_events FOR EACH ROW EXECUTE FUNCTION public.order_outbox_event_within_its_aggregate();
COMMENT ON TRIGGER outbox_events_ordered_within_their_aggregate ON public.outbox_events IS
    'Rule: an outbox event never occurs before an earlier event of its aggregate: it is moved a millisecond past '
    'the latest one. Mechanism: stamp: BEFORE INSERT row trigger running order_outbox_event_within_its_aggregate. '
    'Without it: a merchant could receive a payout''s events out of order.';
