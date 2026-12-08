-- Rule: a webhook delivery keeps its identity, moves only along its lifecycle under a fenced claim, ends immutable,
--   and is deleted only 30 days after it ended.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_webhook_delivery.
-- Without it: a delivery could be sent twice by two workers, or its record lost early.
CREATE TRIGGER webhook_deliveries_identity_guard BEFORE DELETE OR UPDATE ON public.webhook_deliveries FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_delivery();
COMMENT ON TRIGGER webhook_deliveries_identity_guard ON public.webhook_deliveries IS
    'Rule: a webhook delivery keeps its identity, moves only along its lifecycle under a fenced claim, ends '
    'immutable, and is deleted only 30 days after it ended. Mechanism: re-check only: BEFORE DELETE or UPDATE row '
    'trigger running protect_webhook_delivery. Without it: a delivery could be sent twice by two workers, or its '
    'record lost early.';
