BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 33 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 33: the sweep policy table goes, and with it every
-- policy an operator entered. Nothing is swept afterwards until they are
-- entered again -- which is the safe direction, and the reason this rollback
-- needs no data migration: an absent policy means "do not sweep this", and a
-- lane with no policy at all plans nothing.
--
-- The two triggers go with it. custody.go's boot-time check is NOT restored by
-- this file; a rollback that silently re-enabled an environment variable this
-- schema cannot see would be worse than one that leaves sweeping off.
--
-- This file is now the HEAD, so it carries the v1 emptiness guard: golang-migrate
-- runs downs newest-first and `migrate down 1` runs this file and stops.
--
-- THE LOCK MOVES WITH THE GUARD: the guard reads every table to decide whether
-- anything is at stake, and without the lock already held a writer could commit
-- between that read and the statements it gates. Sessions first, always.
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

-- Version 19's guard, carried forward unchanged again -- including the admin_roles
-- exemption, WITHOUT which this file would find every database occupied (that
-- table always holds the seeded security_admin row, and it sorts first) and
-- version 20 would be irreversible by construction rather than by policy.
--
-- WHY admin_roles NEEDED AN EXEMPTION. The up migration SEEDS a row -- `security_admin`,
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

DROP TRIGGER IF EXISTS chain_asset_states_sweep_policy_guard ON public.chain_asset_states;
DROP FUNCTION IF EXISTS public.protect_sweep_capability_with_policy();
DROP TRIGGER IF EXISTS chain_sweep_policies_validate ON public.chain_sweep_policies;
DROP FUNCTION IF EXISTS public.validate_chain_sweep_policy();
DROP TABLE IF EXISTS public.chain_sweep_policies;

COMMIT;
