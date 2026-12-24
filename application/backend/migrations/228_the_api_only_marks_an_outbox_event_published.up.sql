BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 228 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The webhook publisher marks an event published, and no code of the api changes anything else of it.
REVOKE UPDATE ON public.outbox_events FROM fiatless_runtime;
GRANT UPDATE (published_at) ON public.outbox_events TO fiatless_runtime;

COMMIT;
