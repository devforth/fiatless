-- Rule: no more webhook endpoints are active than the quota, which this function holds.
-- Mechanism: advisory lock: BEFORE INSERT row trigger running validate_webhook_endpoint_quota.
-- Without it: two concurrent registrations could each pass the quota and exceed it together.
CREATE TRIGGER webhook_endpoints_quota_guard BEFORE INSERT ON public.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION public.validate_webhook_endpoint_quota();
COMMENT ON TRIGGER webhook_endpoints_quota_guard ON public.webhook_endpoints IS
    'Rule: no more webhook endpoints are active than the quota, which this function holds. Mechanism: advisory '
    'lock: BEFORE INSERT row trigger running validate_webhook_endpoint_quota. Without it: two concurrent '
    'registrations could each pass the quota and exceed it together.';
