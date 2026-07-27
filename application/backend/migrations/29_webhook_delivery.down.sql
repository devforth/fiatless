BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 29 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

LOCK TABLE public.webhook_endpoints, public.webhook_deliveries
    IN ACCESS EXCLUSIVE MODE;

-- Undelivered work would be lost silently, and delivered rows are the only
-- record that an integrator was ever notified. Refuse rather than discard.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.webhook_deliveries
         WHERE status IN ('pending', 'delivering')
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 29 while webhook deliveries are outstanding'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM public.webhook_deliveries) THEN
        RAISE EXCEPTION 'cannot downgrade migration 29 while webhook delivery evidence exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

REVOKE SELECT, INSERT, UPDATE ON TABLE
    public.webhook_endpoints,
    public.webhook_deliveries
FROM fiatless_runtime;

DROP TRIGGER webhook_deliveries_insert_guard ON public.webhook_deliveries;
DROP TRIGGER webhook_deliveries_identity_guard ON public.webhook_deliveries;
DROP FUNCTION public.validate_new_webhook_delivery();
DROP FUNCTION public.protect_webhook_delivery();
DROP TABLE public.webhook_deliveries;

DROP TRIGGER webhook_endpoints_identity_guard ON public.webhook_endpoints;
DROP FUNCTION public.protect_webhook_endpoint();
DROP TABLE public.webhook_endpoints;

COMMIT;
