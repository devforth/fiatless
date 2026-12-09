-- Rule: no more webhook endpoints are active than the quota, which this function holds.
-- Mechanism: advisory lock on the quota key, never changed, then a count.
-- Without it: two concurrent registrations could each pass the quota and exceed it together.
CREATE OR REPLACE FUNCTION public.validate_webhook_endpoint_quota() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    -- Kept in step with maxWebhookEndpoints in internal/repositories/webhook_endpoints.go, which only words the
    -- refusal. This value is the authority.
    quota CONSTANT INTEGER := 50;
    active_count BIGINT;
BEGIN
    IF NEW.status <> 'active' THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(
        hashtextextended('fiatless:webhook_endpoint_quota', 0)
    );
    SELECT count(*) INTO active_count
      FROM public.webhook_endpoints
     WHERE status = 'active';
    IF active_count >= quota THEN
        RAISE EXCEPTION
            'there are already % active webhook endpoints (quota %)',
            active_count, quota
            USING ERRCODE = '54000', CONSTRAINT = 'webhook_endpoint_quota';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_webhook_endpoint_quota() IS
    'Rule: no more webhook endpoints are active than the quota, which this function holds. Mechanism: advisory lock'
    ' on the quota key, never changed, then a count. Without it: two concurrent registrations could each pass the '
    'quota and exceed it together.';

REVOKE ALL ON FUNCTION public.validate_webhook_endpoint_quota() FROM PUBLIC;

-- Rule: no more webhook endpoints are active than the quota, which this function holds.
-- Mechanism: advisory lock: BEFORE INSERT row trigger running validate_webhook_endpoint_quota.
-- Without it: two concurrent registrations could each pass the quota and exceed it together.
CREATE OR REPLACE TRIGGER webhook_endpoints_quota_guard BEFORE INSERT ON public.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION public.validate_webhook_endpoint_quota();
COMMENT ON TRIGGER webhook_endpoints_quota_guard ON public.webhook_endpoints IS
    'Rule: no more webhook endpoints are active than the quota, which this function holds. Mechanism: advisory '
    'lock: BEFORE INSERT row trigger running validate_webhook_endpoint_quota. Without it: two concurrent '
    'registrations could each pass the quota and exceed it together.';
