-- Rule: a webhook delivery opens pending and unclaimed, for an outbox event that exists and an active endpoint.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_webhook_delivery.
-- Without it: a delivery could go to a disabled endpoint or for an event that never happened.
CREATE TRIGGER webhook_deliveries_insert_guard BEFORE INSERT ON public.webhook_deliveries FOR EACH ROW EXECUTE FUNCTION public.validate_new_webhook_delivery();
COMMENT ON TRIGGER webhook_deliveries_insert_guard ON public.webhook_deliveries IS
    'Rule: a webhook delivery opens pending and unclaimed, for an outbox event that exists and an active endpoint. '
    'Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_webhook_delivery. Without it: a '
    'delivery could go to a disabled endpoint or for an event that never happened.';
