-- Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.
-- Mechanism: advisory lock: AFTER DELETE or UPDATE OF permissions statement trigger running
--   assert_console_role_administration.
-- Without it: the console could lock every operator out of role administration, with no way back from the console.
CREATE TRIGGER admin_roles_role_administration_guard AFTER DELETE OR UPDATE OF permissions ON public.admin_roles FOR EACH STATEMENT EXECUTE FUNCTION public.assert_console_role_administration();
COMMENT ON TRIGGER admin_roles_role_administration_guard ON public.admin_roles IS
    'Rule: some account always holds the console keys that grant roles: no role edit or account change leaves none.'
    ' Mechanism: advisory lock: AFTER DELETE or UPDATE OF permissions statement trigger running '
    'assert_console_role_administration. Without it: the console could lock every operator out of role '
    'administration, with no way back from the console.';
