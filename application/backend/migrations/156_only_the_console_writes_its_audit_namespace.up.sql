BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The runtime writes no row in the console's namespace and holds no UPDATE or DELETE on the append-only trail; the
-- console reads no raw history cursor. The function's text is the live one's with the runtime's refusal added.
CREATE OR REPLACE FUNCTION public.enforce_console_audit_namespace()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    -- A row here reads as a person's decision, and the runtime makes none.
    IF current_user = 'fiatless_runtime' AND starts_with(lower(NEW.action), 'admin_console') THEN
        RAISE EXCEPTION 'the runtime may not record admin_console.* actions, not %', NEW.action
            USING ERRCODE = '42501';
    END IF;
    -- Every other writer, the CLI, a worker and the schema owner's fixtures, is untouched. This
    -- constrains one identity, the one that gained INSERT below.
    IF current_user <> 'fiatless_admin' THEN
        RETURN NEW;
    END IF;

    IF NEW.actor_type <> 'admin_user' THEN
        RAISE EXCEPTION 'the console may only record admin_user actions, not %', NEW.actor_type
            USING ERRCODE = '42501';
    END IF;
    IF NEW.action !~ '^admin_console\.[a-z0-9_]+(\.[a-z0-9_]+)*$' THEN
        RAISE EXCEPTION 'the console may only record admin_console.* actions, not %', NEW.action
            USING ERRCODE = '42501';
    END IF;

    -- Read from the database, never from the admin container. The trail is
    -- ordered against rows written by other processes, and a skewed clock in
    -- one of them would interleave an incident's evidence wrongly.
    NEW.occurred_at := clock_timestamp();
    NEW.created_at := clock_timestamp();
    RETURN NEW;
END;
$function$;

REVOKE UPDATE, DELETE ON public.audit_events FROM fiatless_runtime;
REVOKE SELECT ON public.wallet_sync_cursors FROM fiatless_admin;

COMMIT;
