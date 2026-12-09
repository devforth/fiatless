-- Rule: a webhook endpoint is never deleted, keeps its identity, stays disabled once disabled, and its secret
--   version and update time never move back.
-- Mechanism: re-check only, before the update or delete.
-- Without it: an old secret could sign deliveries again, or a disabled URL receive them.
CREATE OR REPLACE FUNCTION public.protect_webhook_endpoint() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'webhook endpoints cannot be deleted; disable them instead'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.url IS DISTINCT FROM OLD.url OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'webhook endpoint identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'disabled' AND NEW.status <> 'disabled' THEN
        RAISE EXCEPTION 'a disabled webhook endpoint stays disabled; register a new URL instead'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.secret_version < OLD.secret_version THEN
        RAISE EXCEPTION 'webhook endpoint secret version cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'webhook endpoint updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_webhook_endpoint() IS
    'Rule: a webhook endpoint is never deleted, keeps its identity, stays disabled once disabled, and its secret '
    'version and update time never move back. Mechanism: re-check only, before the update or delete. Without it: an'
    ' old secret could sign deliveries again, or a disabled URL receive them.';

REVOKE ALL ON FUNCTION public.protect_webhook_endpoint() FROM PUBLIC;

-- Rule: a webhook endpoint is never deleted, keeps its identity, stays disabled once disabled, and its secret
--   version and update time never move back.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_webhook_endpoint.
-- Without it: an old secret could sign deliveries again, or a disabled URL receive them.
CREATE OR REPLACE TRIGGER webhook_endpoints_identity_guard BEFORE DELETE OR UPDATE ON public.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_endpoint();
COMMENT ON TRIGGER webhook_endpoints_identity_guard ON public.webhook_endpoints IS
    'Rule: a webhook endpoint is never deleted, keeps its identity, stays disabled once disabled, and its secret '
    'version and update time never move back. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running'
    ' protect_webhook_endpoint. Without it: an old secret could sign deliveries again, or a disabled URL receive '
    'them.';
