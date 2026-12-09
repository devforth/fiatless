-- Rule: the console records only admin_user actions in the admin_console namespace, on the database's clock, and
--   the runtime records none there.
-- Mechanism: stamp and re-check, before the insert.
-- Without it: a console entry could pose as a system event, or the runtime's as a person's decision.
CREATE OR REPLACE FUNCTION public.validate_console_audit_namespace() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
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
$$;

COMMENT ON FUNCTION public.validate_console_audit_namespace() IS
    'Rule: the console records only admin_user actions in the admin_console namespace, on the database''s clock, '
    'and the runtime records none there. Mechanism: stamp and re-check, before the insert. Without it: a console '
    'entry could pose as a system event, or the runtime''s as a person''s decision.';

REVOKE ALL ON FUNCTION public.validate_console_audit_namespace() FROM PUBLIC;

-- Rule: the console records only admin_user actions in the admin_console namespace, on the database's clock, and
--   the runtime records none there.
-- Mechanism: stamp and re-check: BEFORE INSERT row trigger running validate_console_audit_namespace.
-- Without it: a console entry could pose as a system event, or the runtime's as a person's decision.
CREATE OR REPLACE TRIGGER audit_events_console_namespace BEFORE INSERT ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.validate_console_audit_namespace();
COMMENT ON TRIGGER audit_events_console_namespace ON public.audit_events IS
    'Rule: the console records only admin_user actions in the admin_console namespace, on the database''s clock, '
    'and the runtime records none there. Mechanism: stamp and re-check: BEFORE INSERT row trigger running '
    'validate_console_audit_namespace. Without it: a console entry could pose as a system event, or the runtime''s '
    'as a person''s decision.';
