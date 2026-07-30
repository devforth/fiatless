BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 9 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 9.
--
-- THE EMPTINESS GUARD LIVES HERE NOW, and that is a structural rule rather than a
-- copy-paste. golang-migrate runs downs newest-first, so the guard that gates every
-- rollback has to sit on the HEAD migration's down. G0 put it on version 8 because
-- 8 was the head; this migration moved the head, and a guard left behind on 8 would
-- simply never be reached — `migrate down 1` runs THIS file and stops.
--
-- So every migration added above the baseline must carry it forward. One that
-- forgets silently reopens the hole G0 closed: a rollback of a funded database
-- that drops schema without a word. scripts/migrations/prove-evidence-guard.sh
-- reads the head from the directory for the same reason — a proof that pins the
-- version stops testing the guard the first time a repair lands.
--
-- A NOTE ON WHAT IS NOT HERE. This migration's own hazard is discarding a floor a
-- completed history was certified against: those wallets would keep claiming
-- 'completed' with the evidence for the claim gone, and a re-run would be free to
-- re-certify them from a provider's short page. There is no separate check for it,
-- because a certified wallet is a row in deposit_wallets and the guard below
-- already refuses on any row at all. A second check would read as protection while
-- being unreachable, which is worse than none.

-- THE LOCK MOVES WITH THE GUARD, for the same reason the guard moved.
--
-- G0 deliberately takes this BEFORE the emptiness check: the check reads every
-- table to decide whether anything is at stake, and without the lock already held
-- a writer could commit between that read and the DROPs. Leaving the lock behind on
-- version 8 while the guard sits here would have restored exactly that window —
-- version 8's down is not reached until this file has already decided.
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
                  HINT = 'Rolling back drops the recorded history floors, and below '
                         'this every trigger, constraint and view that enforces the '
                         'money invariants. Export the data first, or repair forward '
                         'with a new migration above this one.';
    END IF;
END;
$evidence$;

ALTER TABLE public.deposit_wallets
    DROP CONSTRAINT IF EXISTS ck_deposit_wallets_history_floor_position;

ALTER TABLE public.deposit_wallets
    DROP COLUMN IF EXISTS history_floor_position;

COMMIT;
