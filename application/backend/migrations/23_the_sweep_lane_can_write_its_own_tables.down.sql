BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 23 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 23: the sweep lane loses the privileges it needs, which
-- restores the state in which every sweep task fails with 42501 every cycle
-- while /readyz still reports the money lane healthy. Rows are untouched:
-- revoking a privilege does not delete evidence.
--
-- Restored PER TABLE rather than by a blanket REVOKE, because the tables did
-- not start from one state: some already carried SELECT for fiatless_runtime,
-- two carried INSERT, one carried UPDATE. Each line below is what
-- has_table_privilege reported on a database at version 22, so the rollback
-- reproduces that exactly and prove-reversible.sh's dump comparison holds.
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



-- REVOKE ONLY THE DELTA, never revoke-then-regrant. A REVOKE that empties a
-- grantee's entry and a following GRANT that re-adds it moves that entry to the
-- END of the table's ACL array, and pg_dump prints the array in order -- so the
-- schema would differ from the one version 22 produced, in text only, forever.
-- prove-reversible.sh compares those dumps and caught exactly that. Each line
-- below therefore removes only the privileges version 23 added to that table.
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_balance_observations FROM fiatless_runtime;
REVOKE SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_broadcast_attempts FROM fiatless_runtime;
REVOKE UPDATE ON TABLE public.evm_sweep_canonical_reorg_account_fences FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_erc20_balance_observations FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_erc20_plan_legs FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_erc20_plans FROM fiatless_runtime;
REVOKE SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_fee_reservations FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_fee_settlements FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_items FROM fiatless_runtime;
REVOKE SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_leg_executions FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_native_plans FROM fiatless_runtime;
REVOKE SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_nonce_allocations FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_reconciliation_cases FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_sessions FROM fiatless_runtime;
REVOKE SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_signed_transaction_intents FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.evm_sweep_transaction_links FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.solana_sweep_transaction_intents FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.tron_sweep_transaction_intents FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.xrpl_sweep_account_reserves FROM fiatless_runtime;
REVOKE INSERT, UPDATE ON TABLE public.xrpl_sweep_transaction_intents FROM fiatless_runtime;

DO $proof$
BEGIN
    -- The two the lane failed on first must be shut again, or the rollback did
    -- not actually restore the prior state.
    IF has_table_privilege('fiatless_runtime', 'public.evm_sweep_fee_reservations', 'SELECT')
       OR has_table_privilege('fiatless_runtime', 'public.evm_sweep_sessions', 'UPDATE') THEN
        RAISE EXCEPTION 'migration 23 rollback did not restore the sweep lane privileges'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
