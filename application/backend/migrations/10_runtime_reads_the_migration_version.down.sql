BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 10 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 10.
--
-- THE EMPTINESS GUARD MOVES AGAIN, for the reason version 9's down states: it
-- lives on the HEAD migration's down because golang-migrate runs downs
-- newest-first, and this migration moved the head. A guard left behind on 9
-- would not be reached — `migrate down 1` runs THIS file and stops.
-- scripts/migrations/prove-evidence-guard.sh reads the head from the directory
-- and drives all four outcomes through it, so a version that forgets to carry
-- the guard forward fails that proof rather than quietly disarming it.
--
-- WHAT THIS ROLLBACK DOES NOT DO. It does not drop public.schema_migrations.
-- That table is golang-migrate's own bookkeeping, not schema this stream owns:
-- `migrate` is holding it open to record the very rollback being run, and
-- dropping it would leave the deployment with no recorded version at all — a
-- far larger failure than the one being rolled back. A migration may grant on a
-- relation it did not create without acquiring the right to destroy it.
--
-- WHAT ROLLING BACK COSTS. Revoking this grant restores the 503: readiness
-- reads that table on every probe and fails closed when it cannot. Rolling back
-- version 10 on a live deployment takes the API out of rotation, so the guard
-- below refusing on any row at all is the correct severity — there is no
-- rollback of this version that a funded database wants.

-- THE LOCK MOVES WITH THE GUARD, as it did at version 9: the guard reads every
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
                  HINT = 'Rolling back revokes the runtime role''s read of the migration '
                         'version, which puts /readyz back at 503, and below this every '
                         'trigger, constraint and view that enforces the money invariants. '
                         'Export the data first, or repair forward with a new migration '
                         'above this one.';
    END IF;
END;
$evidence$;

REVOKE SELECT ON TABLE public.schema_migrations FROM fiatless_runtime;

-- A REVOKE that left the privilege in place would report a rollback that did not
-- happen. It survives when the role holds SELECT from a second source — a grant
-- to PUBLIC, a role membership — none of which this statement can take away, and
-- all of which mean the boundary this version claimed to draw is not the one the
-- database enforces.
DO $proof$
BEGIN
    IF has_table_privilege('fiatless_runtime', 'public.schema_migrations', 'SELECT') THEN
        RAISE EXCEPTION
            'fiatless_runtime still holds SELECT on public.schema_migrations after the '
            'revoke; the privilege comes from somewhere this migration did not grant it'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
