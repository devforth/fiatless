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

-- The first console account's password is printed to the container log, or sits in the environment: a sign-in with it
-- only chooses the account's own password, and the authenticator comes at the next one (admin-app firstPassword.ts).
ALTER TABLE public.admin_users ADD COLUMN password_change_required boolean DEFAULT false NOT NULL;
COMMENT ON COLUMN public.admin_users.password_change_required IS
    'True while the account holds the password the console created it with at its first start; that password only sets a new one.';

-- The console reaches it through version 8's table grant, as it does version 47's columns; the runtime never does.
DO $proof$
BEGIN
    IF NOT has_column_privilege('fiatless_admin', 'public.admin_users', 'password_change_required', 'SELECT')
       OR NOT has_column_privilege('fiatless_admin', 'public.admin_users', 'password_change_required', 'INSERT')
       OR NOT has_column_privilege('fiatless_admin', 'public.admin_users', 'password_change_required', 'UPDATE') THEN
        RAISE EXCEPTION 'fiatless_admin cannot read and write public.admin_users.password_change_required'
            USING ERRCODE = '42501';
    END IF;
    -- A list of privileges is true when any one of them is held.
    IF has_column_privilege('fiatless_runtime', 'public.admin_users', 'password_change_required',
                            'SELECT, INSERT, UPDATE, REFERENCES') THEN
        RAISE EXCEPTION 'fiatless_runtime holds a privilege on public.admin_users.password_change_required'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
