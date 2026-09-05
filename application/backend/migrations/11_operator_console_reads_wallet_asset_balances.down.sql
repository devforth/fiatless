BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 11 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 11.
--
-- THE EMPTINESS GUARD MOVES AGAIN, for the reason versions 9 and 10 state: it
-- lives on the HEAD migration's down because golang-migrate runs downs
-- newest-first, so the head's down is the first statement of any rollback and
-- nothing below it is reachable without passing it. This migration moved the
-- head, so it carries its own copy; a guard left behind on 10 would not be
-- reached, because `migrate down 1` runs THIS file and stops.
--
-- Dropping the view destroys no evidence of its own — a view holds no rows.
-- The guard is here because of what is BELOW it: every rollback of the money
-- schema now starts in this file, and a head that waves one through unguarded
-- disarms the fence for versions 10 down to 8.
--
-- THE LOCK MOVES WITH THE GUARD, as at versions 9 and 10: the guard reads every
-- table to decide whether anything is at stake, and without the lock already
-- held a writer could commit between that read and the statements it gates.
-- Sessions first, always. See rollback_lock_order_test.go for the enforcement.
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

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness  text := NULL;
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
        IF relation = 'projects' THEN
            -- The seeded default project is not evidence: version 8 created it,
            -- and version 8's down removes it. Any OTHER project row is an
            -- operator's.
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
                  HINT = 'Rolling back removes the operator console''s only route to a '
                         'wallet balance, and below this every trigger, constraint and '
                         'view that enforces the money invariants. Export the data first, '
                         'or repair forward with a new migration above this one.';
    END IF;
END;
$evidence$;

-- No IF EXISTS: a rollback that reported success over an absent view would hide
-- a schema that is not the one this version installed.
DROP VIEW public.wallet_asset_balances;

COMMIT;
