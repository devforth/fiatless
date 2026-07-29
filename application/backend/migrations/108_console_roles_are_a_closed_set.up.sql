BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 108 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 108 — the console has three roles, and the database knows them.
--
-- # What was missing
--
-- `admin_users.role` was `VARCHAR(255) NOT NULL` with no constraint, and the
-- application recognised exactly one privileged value: `superadmin`. Every
-- other string — `user`, `Superadmin`, `opreator`, `''` — was accepted by the
-- table and silently meant "no privileges". A typo in a role therefore looked
-- like a successfully created account until the person tried to use it, and a
-- role could never be reasoned about from the schema.
--
-- # The three roles
--
--   observer        read the operator console.
--   operator        read, plus configure networks.
--   security_admin  read, plus administer console accounts.
--
-- operator and security_admin are deliberately incomparable: whoever can add a
-- network cannot grant anybody access, and whoever grants access cannot add a
-- network. application/frontend/admin-app/roles.ts holds the matrix and
-- roles.test.ts asserts every cell of it.
--
-- # Why existing rows map the way they do
--
-- `superadmin` becomes `security_admin`, not `operator`. Both lose something —
-- that is what separating the duties means — but only one of the two choices is
-- recoverable by the deployment itself: a security_admin can create the
-- operator account that configures networks, whereas an operator could not
-- create anybody. Mapping the other way would leave a deployment with no route
-- back to a full set of roles.
--
-- Anything else becomes `observer`: an unrecognised role already had no
-- privileges, so read-only is what it already effectively was.

UPDATE public.admin_users
   SET role = 'security_admin', updated_at = clock_timestamp()
 WHERE role = 'superadmin';

UPDATE public.admin_users
   SET role = 'observer', updated_at = clock_timestamp()
 WHERE role NOT IN ('observer', 'operator', 'security_admin');

ALTER TABLE public.admin_users
    ADD CONSTRAINT ck_admin_users_role
    CHECK (role IN ('observer', 'operator', 'security_admin'));

COMMENT ON COLUMN public.admin_users.role IS
    'One of observer, operator, security_admin. operator and security_admin are incomparable by design; see admin-app/roles.ts.';

COMMIT;
