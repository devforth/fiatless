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

-- The console fills a role carrying this label with seed grants on start, so its own role may never write the label.
CREATE FUNCTION public.enforce_console_role_placeholder_label() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF current_user = 'fiatless_admin' THEN
        RAISE EXCEPTION 'the console may not write the label version 19 reserved for its role placeholders'
            USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.enforce_console_role_placeholder_label() OWNER TO fiatless_schema_owner;

-- Any write that leaves the label on a row: emptying a filled placeholder would re-arm the fill.
CREATE TRIGGER admin_roles_placeholder_label_guard
    BEFORE INSERT OR UPDATE ON public.admin_roles
    FOR EACH ROW
    WHEN (NEW.label = 'Seeded at version 19 from an existing account; the console fills the permissions on boot')
    EXECUTE FUNCTION public.enforce_console_role_placeholder_label();

COMMIT;
