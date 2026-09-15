BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 25 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 25: the four block-hash CHECKs go back to pinning the
-- EVM spelling on every family, which restores the state in which a Tron
-- observation is refused at its INSERT (and, before the Go change that ships
-- with this version, reported stale one lock earlier).
--
-- WHAT THIS ROLLBACK BREAKS, on purpose: a deployment holding a Tron
-- observation or plan cannot come back down without those rows going too, and
-- the restored CHECKs would refuse them. The fence below is what stops that
-- happening quietly.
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

-- The four definitions below are the ones version 5 installed, restated
-- exactly as pg_catalog rendered them before this version changed them.
ALTER TABLE evm_sweep_balance_observations
    DROP CONSTRAINT evm_sweep_balance_observations_block_hash_check;

ALTER TABLE evm_sweep_balance_observations
    ADD CONSTRAINT evm_sweep_balance_observations_block_hash_check
    CHECK (((block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text)));

ALTER TABLE evm_sweep_erc20_balance_observations
    DROP CONSTRAINT evm_sweep_erc20_balance_observations_block_hash_check;

ALTER TABLE evm_sweep_erc20_balance_observations
    ADD CONSTRAINT evm_sweep_erc20_balance_observations_block_hash_check
    CHECK (((block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text)));

ALTER TABLE evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_shape;

ALTER TABLE evm_sweep_native_plans
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_shape
    CHECK (((((fee_mode)::text = 'none'::text) AND ((fee_policy)::text = 'none'::text) AND ((fee_provider)::text = ''::text) AND (fee_policy_digest = ''::text) AND (fee_observed_block_position = 0) AND (fee_observed_block_hash = ''::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (0)::numeric)) OR (((fee_mode)::text = 'legacy'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = ((gas_limit)::numeric * legacy_gas_price_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = ((gas_limit)::numeric * max_fee_per_gas_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'xrpl_drops'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric))));

ALTER TABLE evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor;

ALTER TABLE evm_sweep_erc20_plan_legs
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor
    CHECK (((fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text)));

COMMIT;
