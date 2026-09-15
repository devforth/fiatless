BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 19 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 19 — a console role is a row, and the permissions it holds are data.
--
-- Until now the console's authorization matrix was three role names and ten
-- action names compiled into admin-app/roles.ts: changing who may queue a
-- withdrawal meant editing TypeScript and shipping a container. The role name
-- was pinned here too, by `ck_admin_users_role`, so the two had to move
-- together. This version moves the grants into the database, where a
-- security_admin can edit them, and keeps the vocabulary in code, where it
-- belongs.
--
-- THE SPLIT, and why it falls here. A permission KEY means something only
-- because some line of code asks for it: `wallets:list` matters because the
-- wallets resource's list gate reads it. A key no code checks is not a
-- permission, it is a string. So the catalog of keys is derived at boot from
-- the console's own registered configuration (admin-app/permissions.ts) and is
-- deliberately NOT a table -- there is nothing an operator could usefully add
-- to it, and a table would invite rows that grant nothing. What IS data is the
-- GRANT: which keys a role holds. That is this table.
--
-- Four namespaces, all opaque to this schema:
--   <resourceId>:<action>        a resource's list/show/filter/create/edit/delete
--   page:<path>                  a console page that is not a resource
--   custom:<door>                a backend door the console proxies
--   field:<resourceId>.<column>  a column whose value is withheld without it
-- and `*`, which is every key there is.
--
-- WHY `*` EXISTS, given that a wildcard is exactly the kind of thing this
-- schema cannot validate. A fresh deployment has one account, minted by the
-- console at first boot. If the seeded role that account holds were an
-- enumerated list, then every future permission key -- every resource added,
-- every door built -- would be absent from it, and the first administrator
-- would be locked out of the doors nobody else can open. Betbolt's console
-- has precisely this bug: its bootstrap user holds a role with no row and
-- therefore no permissions. `*` is the fix, and it is honest about the owner's
-- standing decision (2026-09-08) that the identity administrator holds every
-- action. The console's editor expands `*` to an explicit list the first time
-- a human edits the role, so the wildcard is a starting point and not a
-- permanent exemption.
--
-- WHAT THIS SEEDS, and what it deliberately does not. `security_admin` with
-- `*`, plus an empty PLACEHOLDER for every other role a live account already
-- names -- both only because the foreign key below cannot be added while an
-- admin_users row names a role that does not exist. The grant LISTS for
-- `observer` and `operator` are not here: the console writes them at boot from
-- one list in TypeScript (admin-app/seedRoles.ts), which is also what its test
-- asserts against, and writing their forty-odd keys out here as well would be a
-- second copy of a policy, drifting from the first the day a key is renamed.

CREATE TABLE public.admin_roles (
    name character varying(64) NOT NULL,
    label character varying(255) NOT NULL,
    permissions jsonb DEFAULT '[]'::jsonb NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT admin_roles_pkey PRIMARY KEY (name),
    -- The name reaches the console as a URL segment and as a JSON key; keeping
    -- it to one lower-case identifier shape means it never needs escaping and
    -- never differs from another role by case alone.
    CONSTRAINT ck_admin_roles_name CHECK (name ~ '^[a-z][a-z0-9_]{1,63}$'),
    CONSTRAINT ck_admin_roles_label CHECK (btrim(label) <> ''),
    -- An array of non-empty strings, bounded. The KEYS are not validated here
    -- on purpose -- their vocabulary is code -- but the SHAPE is, because the
    -- resolver reads this column on every request and a role holding an object
    -- or a number would fail at the gate rather than at the write. A CHECK
    -- cannot hold a subquery, so the element test is a jsonpath rather than a
    -- NOT EXISTS over jsonb_array_elements.
    --
    -- STRICT, and that word is the whole guard. jsonpath's default lax mode
    -- UNWRAPS nested arrays, so `$[*]` over `[["a"]]` yields the inner string
    -- and the check passes -- a shape this constraint claims to reject and did
    -- not. `strict` disables the unwrapping. (`grantsOf` in permissions.ts
    -- drops a non-string element anyway, so such a row failed closed rather
    -- than dangerously; a constraint that does not do what its name says is
    -- the defect.)
    CONSTRAINT ck_admin_roles_permissions CHECK (
        jsonb_typeof(permissions) = 'array'
        AND jsonb_array_length(permissions) <= 500
        AND NOT jsonb_path_exists(permissions, 'strict $[*] ? (@.type() != "string" || @ == "")')
    )
);

ALTER TABLE public.admin_roles OWNER TO fiatless_schema_owner;

COMMENT ON TABLE public.admin_roles IS
    'Console roles and the permission keys each holds. The key vocabulary is derived in admin-app/permissions.ts; `*` is every key. Editable by a security_admin from the console.';

INSERT INTO public.admin_roles (name, label, permissions) VALUES
    ('security_admin', 'Security Admin — full access', '["*"]'::jsonb);

-- EVERY ROLE A LIVE ACCOUNT ALREADY NAMES, or the foreign key below cannot be
-- added at all.
--
-- The old CHECK admitted three literals, so an upgraded deployment may hold
-- accounts whose role is `observer` or `operator` -- and on such a database
-- seeding `security_admin` alone makes the ALTER fail, mid-migration, with a
-- bare 23503. That is not a hypothetical: it is what any deployment with a
-- read-only operator looks like.
--
-- These rows are PLACEHOLDERS, granting nothing. The console fills a seeded
-- role whose permissions are still empty on its next boot
-- (admin-app/seedRoles.ts), which is where the grant lists live; a role that
-- reaches a gate with an empty array simply holds nothing, so the window
-- between this migration and that boot is closed rather than open.
INSERT INTO public.admin_roles (name, label, permissions)
SELECT DISTINCT
       account.role,
       'Seeded at version 19 from an existing account; the console fills the permissions on boot',
       '[]'::jsonb
  FROM public.admin_users AS account
 WHERE NOT EXISTS (
        SELECT 1 FROM public.admin_roles AS existing WHERE existing.name = account.role);

-- And prove it, because the alternative is discovering it from a failed ALTER.
-- A role name the new CHECK refuses -- anything the old three literals were not
-- -- lands here with the offending value in the message instead.
DO $covered$
DECLARE
    uncovered text;
BEGIN
    SELECT string_agg(DISTINCT account.role, ', ') INTO uncovered
      FROM public.admin_users AS account
     WHERE NOT EXISTS (
            SELECT 1 FROM public.admin_roles AS existing WHERE existing.name = account.role);
    IF uncovered IS NOT NULL THEN
        RAISE EXCEPTION 'cannot reference admin_roles: accounts hold role(s) % that could not be seeded', uncovered
            USING ERRCODE = '23503',
                  HINT = 'The role name must match ^[a-z][a-z0-9_]{1,63}$; rename it before upgrading.';
    END IF;
END;
$covered$;

-- The role name was a closed set of three literals. It is now a reference to a
-- row, which is what makes a fourth role possible without a migration.
--
-- RESTRICT on delete, because a role with holders is not garbage to be
-- collected: dropping it would leave those accounts naming nothing, and a
-- session whose role does not resolve holds no permissions at all. The console
-- surfaces this as "N users hold this role" rather than as a 500.
-- CASCADE on update so renaming a role is one statement and cannot half-apply.
ALTER TABLE public.admin_users DROP CONSTRAINT ck_admin_users_role;

ALTER TABLE public.admin_users
    ADD CONSTRAINT fk_admin_users_role FOREIGN KEY (role)
        REFERENCES public.admin_roles(name) ON UPDATE CASCADE ON DELETE RESTRICT;

COMMENT ON COLUMN public.admin_users.role IS
    'The admin_roles row this account holds. Was a closed set of three literals until version 19; the grants behind the name are now data, in admin_roles.permissions.';

-- THE INVARIANT THE APPLICATION CANNOT HOLD: somebody must still be able to
-- hand out permissions.
--
-- admin-app/lockout.ts asks this question at four doors and refuses with a
-- sentence a human can act on, and that is where an operator meets it. But it
-- cannot be the enforcement, because AdminForth's built-in "Delete checked"
-- runs every selected record's beforeSave hook CONCURRENTLY
-- (adminforth/dist/modules/configValidator.js: `Promise.all(selectedIds.map(...))`)
-- and each hook counts the administrators that exist BEFORE any of the deletes.
-- Select both administrators, click once, and two hooks each see the other's
-- account standing, both pass, both rows go, and the console is unrecoverable
-- without a database client.
--
-- So the count happens here, under one advisory lock, in the transaction that
-- makes the change -- the same shape as enforce_webhook_endpoint_quota in
-- version 8, and for the same reason. The lock serializes every concurrent
-- attempt so the second one counts what the first actually left behind.
--
-- STATEMENT-LEVEL and AFTER, because the question is about the end state rather
-- than about any one row, and a row-level trigger would ask it N times per
-- statement for the same answer.
--
-- `admin_roles:edit` IS SPELLED HERE, and it is the one permission key this
-- schema knows. That is a deliberate, single coupling: the key's vocabulary is
-- code, but an invariant enforced in the application is not an invariant at
-- all. permissions.test.ts asserts this literal matches
-- ROLE_ADMINISTRATION_KEY, so the two cannot drift silently.
--
-- THE EMPTY-CONSOLE EXEMPTION. With no accounts at all there is nothing to
-- protect and nobody to lock out: a fresh database seeds its roles before it
-- mints its first account, and the console re-mints one whenever the table is
-- empty. Enforcing over zero accounts would refuse the seed itself.
CREATE FUNCTION public.enforce_console_role_administration() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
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

ALTER FUNCTION public.enforce_console_role_administration() OWNER TO fiatless_schema_owner;

CREATE TRIGGER admin_users_role_administration_guard
    AFTER DELETE OR UPDATE OF role ON public.admin_users
    FOR EACH STATEMENT EXECUTE FUNCTION public.enforce_console_role_administration();

CREATE TRIGGER admin_roles_role_administration_guard
    AFTER DELETE OR UPDATE OF permissions ON public.admin_roles
    FOR EACH STATEMENT EXECUTE FUNCTION public.enforce_console_role_administration();

-- The console is the only reader and the only writer. fiatless_runtime is not
-- granted anything: no backend lane resolves a console permission, and a role
-- table the runtime can read is a role table the runtime can be tricked into
-- reading. Version 8 grants admin_users the same four verbs to the same role.
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.admin_roles TO fiatless_admin;

-- The grant above and the reference below are both load-bearing and both easy
-- to lose in a rebase, so each is proved rather than assumed. A missing column
-- GRANT has shipped here before and presents as a console that lists an empty
-- table instead of failing.
DO $proof$
BEGIN
    IF NOT has_table_privilege('fiatless_admin', 'public.admin_roles', 'SELECT') THEN
        RAISE EXCEPTION 'fiatless_admin cannot SELECT public.admin_roles'
            USING ERRCODE = '42501';
    END IF;
    IF NOT has_table_privilege('fiatless_admin', 'public.admin_roles', 'UPDATE') THEN
        RAISE EXCEPTION 'fiatless_admin cannot UPDATE public.admin_roles'
            USING ERRCODE = '42501';
    END IF;
    IF has_table_privilege('fiatless_runtime', 'public.admin_roles', 'SELECT') THEN
        RAISE EXCEPTION 'fiatless_runtime can read public.admin_roles'
            USING ERRCODE = '42501';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conname = 'fk_admin_users_role'
          AND conrelid = 'public.admin_users'::regclass
          AND confrelid = 'public.admin_roles'::regclass
    ) THEN
        RAISE EXCEPTION 'admin_users.role does not reference admin_roles'
            USING ERRCODE = '23503';
    END IF;
END;
$proof$;

COMMIT;
