BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 47 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 47 — a console sign-in takes a second factor.
-- NULL: the account sets up an authenticator at its next sign-in.
ALTER TABLE public.admin_users ADD COLUMN twofa_secret text;
-- A code is accepted once: its time step and every earlier one are spent.
ALTER TABLE public.admin_users ADD COLUMN twofa_last_step bigint;

COMMENT ON COLUMN public.admin_users.twofa_secret IS
    'TOTP secret of the console second factor; NULL sets one up at the next sign-in. Read by fiatless_admin only.';
COMMENT ON COLUMN public.admin_users.twofa_last_step IS
    'Last TOTP time step (unix time / 30 s) a sign-in accepted; a code at or below it is a replay. Read by fiatless_admin only.';

-- The console reaches both through version 8's table grant; a runtime column grant would pass every table check.
DO $proof$
DECLARE
    factor_column text;
BEGIN
    FOREACH factor_column IN ARRAY ARRAY['twofa_secret', 'twofa_last_step'] LOOP
        IF NOT has_column_privilege('fiatless_admin', 'public.admin_users', factor_column, 'SELECT')
           OR NOT has_column_privilege('fiatless_admin', 'public.admin_users', factor_column, 'UPDATE') THEN
            RAISE EXCEPTION 'fiatless_admin cannot read and write public.admin_users.%', factor_column
                USING ERRCODE = '42501';
        END IF;
        -- A list of privileges is true when any one of them is held.
        IF has_column_privilege('fiatless_runtime', 'public.admin_users', factor_column,
                                'SELECT, INSERT, UPDATE, REFERENCES') THEN
            RAISE EXCEPTION 'fiatless_runtime holds a privilege on public.admin_users.%', factor_column
                USING ERRCODE = '42501';
        END IF;
    END LOOP;
END;
$proof$;

COMMIT;
