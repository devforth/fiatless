BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 21 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 21: the four reason columns go back to being
-- format-checked but not required, which is to say back to admitting a terminal
-- state that records no reason.
--
-- WHAT THIS ROLLBACK RESTORES IS A DEFECT, and unusually for these files it
-- cannot strand any data: version 21 only made the constraints STRICTER, so
-- every row that satisfies the new spelling satisfies the old one. The fence
-- below is therefore not protecting the rows from this change -- it is here
-- because this file is now the HEAD, and the v1 emptiness guard lives on the
-- head's down where `migrate down 1` is guaranteed to reach it. Versions 9
-- through 20 each say the same; this is the copy that moves with the head.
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


-- Restored character for character from pg_get_constraintdef on a database at
-- version 20, rather than retyped: a rollback that leaves a differently-spelled
-- CHECK with the same meaning reads as a schema difference forever afterwards,
-- and prove-reversible.sh compares the dumps.

ALTER TABLE evm_sweep_sessions
    DROP CONSTRAINT ck_evm_sweep_sessions_cancellation;

ALTER TABLE evm_sweep_sessions
    ADD CONSTRAINT ck_evm_sweep_sessions_cancellation
    CHECK (((((status)::text = 'cancelled'::text) AND (cancelled_by IS NOT NULL) AND (btrim((cancelled_by)::text) <> ''::text) AND ((cancel_reason_code)::text = 'cancelled_before_sign'::text) AND (cancelled_at IS NOT NULL) AND (cancelled_at >= created_at) AND (updated_at >= cancelled_at) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)) OR (((status)::text <> 'cancelled'::text) AND (cancelled_by IS NULL) AND (cancel_reason_code IS NULL) AND (cancelled_at IS NULL))));

ALTER TABLE evm_sweep_reconciliation_cases
    DROP CONSTRAINT ck_evm_sweep_reconciliation_resolution;

ALTER TABLE evm_sweep_reconciliation_cases
    ADD CONSTRAINT ck_evm_sweep_reconciliation_resolution
    CHECK (((((status)::text = 'resolved'::text) AND ((resolution_code)::text = ANY (ARRAY[('observed_exact_transaction'::character varying)::text, ('rebroadcast_accepted'::character varying)::text])) AND (resolution_actor_id IS NOT NULL) AND (btrim((resolution_actor_id)::text) <> ''::text) AND (resolved_at IS NOT NULL)) OR (((status)::text <> 'resolved'::text) AND (resolution_code IS NULL) AND (resolution_actor_id IS NULL) AND (resolved_at IS NULL))));

ALTER TABLE evm_sweep_reconciliation_cases
    DROP CONSTRAINT ck_evm_sweep_reconciliation_error;

ALTER TABLE evm_sweep_reconciliation_cases
    ADD CONSTRAINT ck_evm_sweep_reconciliation_error
    CHECK ((((last_safe_error_code IS NULL) AND (last_error_at IS NULL)) OR (((last_safe_error_code)::text ~ '^[a-z][a-z0-9_]{0,99}$'::text) AND (last_error_at IS NOT NULL))));

ALTER TABLE evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle;

ALTER TABLE evm_sweep_fee_reservations
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle
    CHECK (((((status)::text = 'active'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'released'::text) AND ((release_reason_code)::text = ANY (ARRAY[('session_cancelled'::character varying)::text, ('expired_without_inclusion'::character varying)::text, ('preparation_attempts_exhausted'::character varying)::text])) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'consumed'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NOT NULL))));

COMMIT;
