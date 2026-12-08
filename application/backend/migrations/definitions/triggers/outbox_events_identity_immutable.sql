-- Rule: an outbox event keeps its identity and payload, and once published never changes.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_outbox_event_identity.
-- Without it: a webhook could tell a merchant something other than what happened.
CREATE TRIGGER outbox_events_identity_immutable BEFORE UPDATE ON public.outbox_events FOR EACH ROW EXECUTE FUNCTION public.protect_outbox_event_identity();
COMMENT ON TRIGGER outbox_events_identity_immutable ON public.outbox_events IS
    'Rule: an outbox event keeps its identity and payload, and once published never changes. Mechanism: re-check '
    'only: BEFORE UPDATE row trigger running protect_outbox_event_identity. Without it: a webhook could tell a '
    'merchant something other than what happened.';
