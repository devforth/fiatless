BEGIN;
SET LOCAL search_path = pg_catalog, public;

DROP TRIGGER IF EXISTS webhook_endpoints_quota_guard ON public.webhook_endpoints;
DROP FUNCTION IF EXISTS public.enforce_webhook_endpoint_quota();

COMMIT;
