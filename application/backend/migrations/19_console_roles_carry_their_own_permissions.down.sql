BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 19 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 19: the role name goes back to being a closed set of
-- three literals, and the grants behind it go back to being TypeScript.
--
-- WHAT THIS ROLLBACK CANNOT PUT BACK. Every permission edit a security_admin
-- made from the console -- the whole point of version 19 -- is in
-- admin_roles.permissions and nowhere else. Dropping the table discards it.
-- That is correct rather than regrettable: a schema rollback accompanies an
-- application rollback, and the code being restored reads its matrix from
-- roles.ts and would ignore these rows entirely.
--
-- THE EMPTINESS GUARD MOVES AGAIN, for the reason versions 9 through 17 state:
-- it lives on the HEAD migration's down because golang-migrate runs downs
-- newest-first, so the head's down is the first statement of any rollback and
-- nothing below it is reachable without passing it. This migration moved the
-- head, so it carries its own copy forward; the copies left behind on 17 and
-- below stay where they are, because `migrate down 1` runs THIS file and stops.
-- rollback_lock_order_test.go asserts it, against whichever version is highest
-- on disk.
--
-- THE LOCK MOVES WITH THE GUARD, as at versions 9 through 17: the guard reads
-- every table to decide whether anything is at stake, and without the lock
-- already held a writer could commit between that read and the statements it
-- gates. Sessions first, always. See rollback_lock_order_test.go.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;
-- The two tables this file rewrites, so the guard's reading of them below and
-- the statements it gates see the same rows.
LOCK TABLE public.admin_roles, public.admin_users IN ACCESS EXCLUSIVE MODE;

-- Version 17's guard, with ONE arm added.
--
-- WHY admin_roles NEEDED AN EXEMPTION, and why it is the same shape as the one
-- `projects` already had. The up migration SEEDS a row -- `security_admin`,
-- because the foreign key cannot be added while the live account names a role
-- with no row. admin_roles sorts first alphabetically, so without an exemption
-- this loop would find it occupied on EVERY database the moment version 19
-- applied, including a pristine one, and version 19 would be irreversible by
-- construction rather than by policy. The exemption admits exactly the row the
-- up migration wrote and nothing else; a role somebody created is evidence and
-- still stops the rollback, one fence further down, with a message that says
-- what to do about it.
DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSIF relation = 'projects' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE id <> %L'
                '     OR metadata->>''provisioned_by'' IS DISTINCT FROM %L)',
                relation, '00000000-0000-0000-0000-000000000001',
                'migration:8_functions_triggers_views_constraints_grants') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

-- THE SECOND FENCE, for what the guard above deliberately exempts.
--
-- A fourth role is exactly what version 19 made possible, and it is the one
-- thing the old schema has no room for: `ck_admin_users_role` admits three
-- literals, so an account holding `finance` makes restoring that CHECK fail --
-- somewhere in the middle of a rollback, with a bare 23514 naming a constraint
-- and not a cause. A custom role with no holders would vanish silently and take
-- with it a grant somebody designed. Both are refused here, with the name in
-- the message and an instruction that can be followed.
DO $fence$
DECLARE
    custom_roles text;
    stranded_users integer;
BEGIN
    SELECT string_agg(name, ', ' ORDER BY name) INTO custom_roles
      FROM admin_roles
     WHERE name NOT IN ('observer', 'operator', 'security_admin');

    IF custom_roles IS NOT NULL THEN
        SELECT count(*) INTO stranded_users
          FROM admin_users
         WHERE role NOT IN ('observer', 'operator', 'security_admin');

        RAISE EXCEPTION 'refusing to roll back version 19: console roles % exist and the restored schema admits only observer, operator and security_admin (% account(s) hold one). Reassign those accounts and delete the roles from the console first.',
            custom_roles, stranded_users
            USING ERRCODE = '55000';
    END IF;
END;
$fence$;

-- Both triggers and the function they share. Dropping admin_roles below takes
-- its own trigger with it, but the one on admin_users would survive and fire
-- against a table that no longer exists -- so the order here is: detach, then
-- drop the table.
DROP TRIGGER admin_users_role_administration_guard ON public.admin_users;
DROP TRIGGER admin_roles_role_administration_guard ON public.admin_roles;
DROP FUNCTION public.enforce_console_role_administration();

ALTER TABLE public.admin_users DROP CONSTRAINT fk_admin_users_role;

-- Version 7's constraint, restored character for character: a rollback that
-- leaves behind a differently-spelled CHECK with the same meaning reads as a
-- schema difference forever afterwards.
ALTER TABLE public.admin_users
    ADD CONSTRAINT ck_admin_users_role CHECK (((role)::text = ANY (ARRAY[('observer'::character varying)::text, ('operator'::character varying)::text, ('security_admin'::character varying)::text])));

COMMENT ON COLUMN public.admin_users.role IS
    'One of observer, operator, security_admin. operator and security_admin are incomparable by design; see admin-app/roles.ts.';

DROP TABLE public.admin_roles;

COMMIT;
