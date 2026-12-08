-- Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.
-- Mechanism: advisory lock: AFTER DELETE or UPDATE OF role statement trigger running
--   assert_console_role_administration.
-- Without it: the console could lock every operator out of role administration, with no way back from the console.
CREATE TRIGGER admin_users_role_administration_guard AFTER DELETE OR UPDATE OF role ON public.admin_users FOR EACH STATEMENT EXECUTE FUNCTION public.assert_console_role_administration();
COMMENT ON TRIGGER admin_users_role_administration_guard ON public.admin_users IS
    'Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.'
    ' Mechanism: advisory lock: AFTER DELETE or UPDATE OF role statement trigger running '
    'assert_console_role_administration. Without it: the console could lock every operator out of role '
    'administration, with no way back from the console.';
