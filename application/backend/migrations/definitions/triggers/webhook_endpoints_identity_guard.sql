-- Rule: a webhook endpoint is never deleted, keeps its identity, stays disabled once disabled, and its secret
--   version and update time never move back.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_webhook_endpoint.
-- Without it: an old secret could sign deliveries again, or a disabled URL receive them.
CREATE TRIGGER webhook_endpoints_identity_guard BEFORE DELETE OR UPDATE ON public.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_endpoint();
COMMENT ON TRIGGER webhook_endpoints_identity_guard ON public.webhook_endpoints IS
    'Rule: a webhook endpoint is never deleted, keeps its identity, stays disabled once disabled, and its secret '
    'version and update time never move back. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running'
    ' protect_webhook_endpoint. Without it: an old secret could sign deliveries again, or a disabled URL receive '
    'them.';
