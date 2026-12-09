-- Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.
-- Mechanism: advisory lock 'fiatless:console_role_administration' after each statement, then a re-check of who
--   holds both keys.
-- Without it: the console could lock every operator out of role administration, with no way back from the console.
CREATE OR REPLACE FUNCTION public.assert_console_role_administration() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    -- Kept in step with ROLE_ADMINISTRATION_KEYS in admin-app/lockout.ts, which
    -- permissions.test.ts asserts by reading this file. Both keys, not just the
    -- write: AdminForth loads the record through the show gate before the edit
    -- form renders, so an account holding only the write cannot reach the page
    -- and is no way out of a lockout.
    administration_keys CONSTANT JSONB := '["admin_roles:edit", "admin_roles:show"]'::jsonb;
    administrators BIGINT;
    accounts BIGINT;
BEGIN
    PERFORM pg_advisory_xact_lock(hashtextextended('fiatless:console_role_administration', 0));

    SELECT count(*) INTO accounts FROM public.admin_users;
    IF accounts = 0 THEN
        RETURN NULL;
    END IF;

    SELECT count(*) INTO administrators
      FROM public.admin_users AS account
      JOIN public.admin_roles AS held ON held.name = account.role
     WHERE held.permissions @> administration_keys
        OR held.permissions @> '["*"]'::jsonb;

    IF administrators = 0 THEN
        RAISE EXCEPTION
            'refusing to leave no account holding %: the console could not grant them back',
            administration_keys
            USING ERRCODE = '23514',
                  HINT = 'Grant them to another account first.';
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.assert_console_role_administration() IS
    'Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.'
    ' Mechanism: advisory lock ''fiatless:console_role_administration'' after each statement, then a re-check of '
    'who holds both keys. Without it: the console could lock every operator out of role administration, with no way'
    ' back from the console.';

REVOKE ALL ON FUNCTION public.assert_console_role_administration() FROM PUBLIC;

-- Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.
-- Mechanism: advisory lock: AFTER DELETE or UPDATE OF permissions statement trigger running
--   assert_console_role_administration.
-- Without it: the console could lock every operator out of role administration, with no way back from the console.
CREATE OR REPLACE TRIGGER admin_roles_role_administration_guard AFTER DELETE OR UPDATE OF permissions ON public.admin_roles FOR EACH STATEMENT EXECUTE FUNCTION public.assert_console_role_administration();
COMMENT ON TRIGGER admin_roles_role_administration_guard ON public.admin_roles IS
    'Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.'
    ' Mechanism: advisory lock: AFTER DELETE or UPDATE OF permissions statement trigger running '
    'assert_console_role_administration. Without it: the console could lock every operator out of role '
    'administration, with no way back from the console.';

-- Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.
-- Mechanism: advisory lock: AFTER DELETE or UPDATE OF role statement trigger running
--   assert_console_role_administration.
-- Without it: the console could lock every operator out of role administration, with no way back from the console.
CREATE OR REPLACE TRIGGER admin_users_role_administration_guard AFTER DELETE OR UPDATE OF role ON public.admin_users FOR EACH STATEMENT EXECUTE FUNCTION public.assert_console_role_administration();
COMMENT ON TRIGGER admin_users_role_administration_guard ON public.admin_users IS
    'Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.'
    ' Mechanism: advisory lock: AFTER DELETE or UPDATE OF role statement trigger running '
    'assert_console_role_administration. Without it: the console could lock every operator out of role '
    'administration, with no way back from the console.';
