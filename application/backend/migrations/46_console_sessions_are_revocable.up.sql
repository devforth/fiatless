BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 46 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 46 — console sign-ins are rows, so a revoke ends one at once and a restart keeps the rest.
-- A revoked row stays until it expires, so a late touch of that session cannot bring it back.
CREATE TABLE public.admin_console_sessions (
    key text NOT NULL,
    value text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    revoked_at timestamp with time zone,
    CONSTRAINT admin_console_sessions_pkey PRIMARY KEY (key)
);

ALTER TABLE public.admin_console_sessions OWNER TO fiatless_schema_owner;

-- The console alone reads and writes it: who is signed in, and from where, is not the runtime's business.
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.admin_console_sessions TO fiatless_admin;

DO $proof$
DECLARE
    privilege text;
BEGIN
    FOREACH privilege IN ARRAY ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE'] LOOP
        IF NOT has_table_privilege('fiatless_admin', 'public.admin_console_sessions', privilege) THEN
            RAISE EXCEPTION 'fiatless_admin cannot % public.admin_console_sessions', privilege
                USING ERRCODE = '42501';
        END IF;
    END LOOP;
    -- A list of privileges is true when any one of them is held.
    IF has_table_privilege('fiatless_runtime', 'public.admin_console_sessions',
                           'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER') THEN
        RAISE EXCEPTION 'fiatless_runtime holds a privilege on public.admin_console_sessions'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
