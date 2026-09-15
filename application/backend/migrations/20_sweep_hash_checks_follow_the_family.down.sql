BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 20 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 20: the three shared sweep hash CHECKs go back to
-- pinning the EVM spelling on every family.
--
-- WHAT THIS ROLLBACK BREAKS, on purpose. The restored CHECKs refuse a Tron
-- sweep intent -- that is the defect version 20 removed -- so a deployment that
-- has swept on Tron since cannot come back down without its sweep rows going
-- too. The fence below is what stops that happening quietly: every one of these
-- tables is empty or the rollback refuses.
--
-- THE EMPTINESS GUARD MOVES AGAIN, for the reason versions 9 through 19 state:
-- it lives on the HEAD migration's down because golang-migrate runs downs
-- newest-first, so the head's down is the first statement of any rollback and
-- nothing below it is reachable without passing it. This migration moved the
-- head, so it carries its own copy forward; the copy left on 19 stays where it
-- is, because `migrate down 1` runs THIS file and stops.
-- rollback_lock_order_test.go asserts it against whichever version is highest
-- on disk.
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

-- Version 19's guard, carried forward unchanged -- including the admin_roles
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

-- Version 5's three constraints, restored character for character from
-- 5_consolidation_holds_bitcoin_utxos.up.sql: a rollback that leaves behind a
-- differently-spelled CHECK with the same meaning reads as a schema difference
-- forever afterwards.
ALTER TABLE evm_sweep_signed_transaction_intents
    DROP CONSTRAINT evm_sweep_signed_transaction_intents_tx_hash_check;

ALTER TABLE evm_sweep_signed_transaction_intents
    ADD CONSTRAINT evm_sweep_signed_transaction_intents_tx_hash_check
    CHECK (((tx_hash ~ '^0x[0-9a-f]{64}$'::text) OR (tx_hash ~ '^0x[0-9a-f]{128}$'::text)));

ALTER TABLE evm_sweep_transaction_links
    DROP CONSTRAINT evm_sweep_transaction_links_tx_hash_check;

ALTER TABLE evm_sweep_transaction_links
    ADD CONSTRAINT evm_sweep_transaction_links_tx_hash_check
    CHECK (((tx_hash ~ '^0x[0-9a-f]{64}$'::text) OR (tx_hash ~ '^0x[0-9a-f]{128}$'::text)));

ALTER TABLE evm_sweep_canonical_reorg_cases
    DROP CONSTRAINT evm_sweep_canonical_reorg_cases_tx_hash_check;

ALTER TABLE evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_tx_hash_check
    CHECK (((tx_hash ~ '^0x[0-9a-f]{64}$'::text) OR (tx_hash ~ '^0x[0-9a-f]{128}$'::text)));

ALTER TABLE evm_sweep_broadcast_attempts
    DROP CONSTRAINT ck_evm_sweep_broadcast_attempts_result;

ALTER TABLE evm_sweep_broadcast_attempts
    ADD CONSTRAINT ck_evm_sweep_broadcast_attempts_result CHECK (
        ((((status)::text = 'started'::text) AND (completed_at IS NULL) AND (provider_reference IS NULL) AND (safe_error_code IS NULL)) OR (((status)::text = 'accepted'::text) AND (completed_at IS NOT NULL) AND ((provider_reference ~ '^0x[0-9a-f]{64}$'::text) OR (provider_reference ~ '^0x[0-9a-f]{128}$'::text)) AND (safe_error_code IS NULL)) OR (((status)::text = ANY (ARRAY[('rejected'::character varying)::text, ('ambiguous'::character varying)::text])) AND (completed_at IS NOT NULL) AND (provider_reference IS NULL) AND ((safe_error_code)::text ~ '^[a-z][a-z0-9_]{0,99}$'::text)))
    );

COMMIT;
