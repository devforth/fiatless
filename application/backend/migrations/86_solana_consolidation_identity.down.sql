-- Migration 86 rollback — the shared sweep schema forgets Solana.
--
-- It restores migrations 8, 25, 26, 34, 35, 36, 37 and 39 exactly, and it
-- REFUSES rather than truncating if any Solana row already exists. A rollback
-- that dropped the vocabulary out from under live evidence would leave a signed
-- intent whose protocol no trigger admits: the next unrelated write to that
-- lane would raise, naming neither the row nor this rollback.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 86 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Refuse while Solana evidence exists.
--
-- Every ADD CONSTRAINT below validates existing rows, so a live Solana row would
-- abort this transaction anyway -- with a constraint name and no explanation of
-- which rollback produced it. Saying it here turns that into an operator-readable
-- refusal naming the count and the reason.
--
-- The three counts are the ones that identify a Solana row unambiguously: the
-- intent's protocol, and the fee mode on each of the two plan tables. Addresses
-- deliberately are not counted, because they do not need to be -- a Solana
-- address is 35 to 44 base58 characters and no restored arm matches that band,
-- so the restored CHECK refuses it on its own. This guard exists to make the
-- refusal legible, not to add one.
DO $migration86_down_guard$
DECLARE
    live BIGINT;
BEGIN
    SELECT count(*) INTO live
      FROM public.evm_sweep_signed_transaction_intents
     WHERE protocol = 'solana';
    IF live > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 86: % signed sweep intents are Solana', live
            USING ERRCODE = '55000';
    END IF;
    SELECT count(*) INTO live
      FROM public.evm_sweep_native_plans
     WHERE fee_mode = 'solana_lamports';
    IF live > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 86: % native sweep plans are priced in lamports', live
            USING ERRCODE = '55000';
    END IF;
    SELECT count(*) INTO live
      FROM public.evm_sweep_erc20_plan_legs
     WHERE fee_mode = 'solana_lamports';
    IF live > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 86: % token sweep legs are priced in lamports', live
            USING ERRCODE = '55000';
    END IF;
END;
$migration86_down_guard$;

-- Sessions FIRST. Same rule and same reason as the up: a rollback that reaches
-- an execution table before evm_sweep_sessions closes the cycle a live queue
-- writer holds and is killed as a deadlock instead of refusing cleanly.
LOCK TABLE public.evm_sweep_sessions,
           public.evm_sweep_balance_observations,
           public.evm_sweep_broadcast_attempts,
           public.evm_sweep_canonical_reorg_cases,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_items,
           public.evm_sweep_leg_executions,
           public.evm_sweep_native_plans,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_transaction_links,
           public.evm_account_nonce_states IN ACCESS EXCLUSIVE MODE;

-- ── 1. Addresses go back to two arms, each carrying its own exclusion ───────
--
-- Discovery is from the catalogue and keyed on the SOLANA arm, so this rollback
-- restores exactly the constraints the up widened -- no more and no fewer -- and
-- the count assertion refuses a silent no-op.
DO $migration86_down_addresses$
DECLARE
    target RECORD;
    address_column TEXT;
    extra_clause TEXT;
    restored INTEGER := 0;
BEGIN
    FOR target IN
        SELECT relation.relname AS table_name,
               constraint_row.conname AS constraint_name,
               pg_get_constraintdef(constraint_row.oid) AS definition
          FROM pg_constraint AS constraint_row
          JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
          JOIN pg_namespace AS schema_row ON schema_row.oid = relation.relnamespace
         WHERE schema_row.nspname = 'public'
           AND constraint_row.contype = 'c'
           AND relation.relname LIKE 'evm_sweep%'
           AND pg_get_constraintdef(constraint_row.oid)
               LIKE '%1nc1nerator11111111111111111111111111111111%'
         ORDER BY relation.relname, constraint_row.conname
    LOOP
        address_column := (regexp_match(
            target.definition,
            '\(([a-z_]+) ~ ''\^0x\[0-9a-f\]\{40\}\$'''))[1];
        IF address_column IS NULL THEN
            RAISE EXCEPTION 'migration 86 rollback cannot identify the address column of %.%',
                target.table_name, target.constraint_name
                USING ERRCODE = '23514';
        END IF;
        IF target.definition LIKE '%<> source_address%' THEN
            extra_clause := format(' AND %I <> source_address', address_column);
        ELSE
            extra_clause := '';
        END IF;

        EXECUTE format(
            'ALTER TABLE public.%I DROP CONSTRAINT %I',
            target.table_name, target.constraint_name);
        EXECUTE format(
            'ALTER TABLE public.%I ADD CONSTRAINT %I CHECK ('
            || '('
            || '%I ~ ''^0x[0-9a-f]{40}$'''
            || ' AND %I <> ''0x0000000000000000000000000000000000000000'''
            || ') OR ('
            || '%I ~ ''^T[1-9A-HJ-NP-Za-km-z]{33}$'''
            || ' AND %I <> ''T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'''
            || ')%s)',
            target.table_name, target.constraint_name,
            address_column, address_column,
            address_column, address_column,
            extra_clause);
        restored := restored + 1;
    END LOOP;

    IF restored <> 19 THEN
        RAISE EXCEPTION
            'migration 86 rollback expected 19 sweep address shapes, found %', restored
            USING ERRCODE = '23514';
    END IF;
END;
$migration86_down_addresses$;

-- Migration 8's form, restated. Both arms carry their own exclusion here, which
-- is what the up hoisted.
ALTER TABLE public.evm_account_nonce_states
    DROP CONSTRAINT ck_evm_account_nonce_states_address,
    ADD CONSTRAINT ck_evm_account_nonce_states_address CHECK (
        (
            address ~ '^0x[0-9a-f]{40}$' AND
            address <> '0x0000000000000000000000000000000000000000'
        ) OR (
            address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' AND
            address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'
        )
    );

-- ── 2. A transaction id is 32 bytes again ──────────────────────────────────
DO $migration86_down_hashes$
DECLARE
    target RECORD;
    restored INTEGER := 0;
BEGIN
    FOR target IN
        SELECT *
          FROM (VALUES
              ('evm_sweep_signed_transaction_intents',
               'evm_sweep_signed_transaction_intents_tx_hash_check'),
              ('evm_sweep_transaction_links',
               'evm_sweep_transaction_links_tx_hash_check'),
              ('evm_sweep_canonical_reorg_cases',
               'evm_sweep_canonical_reorg_cases_tx_hash_check')
          ) AS t(table_name, constraint_name)
    LOOP
        EXECUTE format(
            'ALTER TABLE public.%I DROP CONSTRAINT %I',
            target.table_name, target.constraint_name);
        EXECUTE format(
            'ALTER TABLE public.%I ADD CONSTRAINT %I '
            || 'CHECK (tx_hash ~ ''^0x[0-9a-f]{64}$'')',
            target.table_name, target.constraint_name);
        restored := restored + 1;
    END LOOP;
    IF restored <> 3 THEN
        RAISE EXCEPTION 'migration 86 rollback expected 3 tx-hash shapes, found %', restored
            USING ERRCODE = '23514';
    END IF;
END;
$migration86_down_hashes$;

ALTER TABLE public.evm_sweep_broadcast_attempts
    DROP CONSTRAINT ck_evm_sweep_broadcast_attempts_result,
    ADD CONSTRAINT ck_evm_sweep_broadcast_attempts_result CHECK (
        (
            status = 'started' AND completed_at IS NULL AND
            provider_reference IS NULL AND safe_error_code IS NULL
        ) OR (
            status = 'accepted' AND completed_at IS NOT NULL AND
            provider_reference ~ '^0x[0-9a-f]{64}$' AND
            safe_error_code IS NULL
        ) OR (
            status IN ('rejected','ambiguous') AND completed_at IS NOT NULL AND
            provider_reference IS NULL AND
            safe_error_code ~ '^[a-z][a-z0-9_]{0,99}$'
        )
    );

-- ── 3. The lamport fee mode goes away ──────────────────────────────────────
--
-- The shapes are dropped before the vocabulary: a mode still named by a shape
-- arm whose enum no longer admits it is a dead arm nothing can reach, and
-- leaving one behind is how a later reader concludes the mode still exists.
ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_shape,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_shape CHECK (
        (
            fee_mode = 'none' AND fee_policy = 'none' AND fee_provider = '' AND
            fee_policy_digest = '' AND fee_observed_block_position = 0 AND
            fee_observed_block_hash = '' AND fee_observed_base_fee_atomic = 0 AND
            gas_limit = 0 AND
            legacy_gas_price_atomic = 0 AND max_priority_fee_atomic = 0 AND
            max_fee_per_gas_atomic = 0 AND maximum_fee_atomic = 0
        ) OR (
            fee_mode = 'legacy' AND fee_policy IN ('slow','normal','fast') AND
            fee_policy_digest ~ '^sha256:[0-9a-f]{64}$' AND
            fee_provider ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND
            fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
            fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000' AND
            fee_observed_base_fee_atomic = 0 AND
            gas_limit > 0 AND legacy_gas_price_atomic > 0 AND
            max_priority_fee_atomic = 0 AND max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic = gas_limit * legacy_gas_price_atomic
        ) OR (
            fee_mode = 'eip1559' AND fee_policy IN ('slow','normal','fast') AND
            fee_policy_digest ~ '^sha256:[0-9a-f]{64}$' AND
            fee_provider ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND
            fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
            fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000' AND
            gas_limit > 0 AND legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic > 0 AND
            max_fee_per_gas_atomic >= max_priority_fee_atomic AND
            maximum_fee_atomic = gas_limit * max_fee_per_gas_atomic
        ) OR (
            fee_mode = 'tron_resource' AND fee_policy IN ('slow','normal','fast') AND
            fee_policy_digest ~ '^sha256:[0-9a-f]{64}$' AND
            fee_provider ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND
            fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
            fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000' AND
            fee_observed_base_fee_atomic = 0 AND
            gas_limit = 0 AND legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic = 0 AND max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic > 0
        )
    );

ALTER TABLE public.evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape CHECK (
        (
            fee_mode = 'legacy' AND fee_observed_base_fee_atomic = 0 AND
            gas_limit > 0 AND
            legacy_gas_price_atomic > 0 AND max_priority_fee_atomic = 0 AND
            max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic = gas_limit * legacy_gas_price_atomic
        ) OR (
            fee_mode = 'eip1559' AND gas_limit > 0 AND
            legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic > 0 AND
            max_fee_per_gas_atomic >= max_priority_fee_atomic AND
            maximum_fee_atomic = gas_limit * max_fee_per_gas_atomic
        ) OR (
            fee_mode = 'tron_resource' AND fee_observed_base_fee_atomic = 0 AND
            gas_limit = 0 AND legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic = 0 AND max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic > 0
        )
    );

ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_mode,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_mode CHECK (
        fee_mode IN ('none','legacy','eip1559','tron_resource')
    );

ALTER TABLE public.evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_mode,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_mode CHECK (
        fee_mode IN ('legacy','eip1559','tron_resource')
    );

-- ── 3b/3c. The money shapes go back to one signer paying its own fee ───────
ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_outcome,
    ADD CONSTRAINT ck_evm_sweep_native_plans_outcome CHECK (
        (
            outcome = 'zero_balance' AND balance_ceiling_atomic = 0 AND
            fee_mode = 'none' AND amount_atomic = 0
        ) OR (
            outcome = 'below_threshold' AND balance_ceiling_atomic > 0 AND
            amount_atomic = 0
        ) OR (
            outcome = 'native_transfer' AND balance_ceiling_atomic > 0 AND
            fee_mode <> 'none' AND amount_atomic > 0 AND
            balance_ceiling_atomic = retain_amount_atomic + maximum_fee_atomic +
                                     amount_atomic
        )
    );

ALTER TABLE public.evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_kind_shape,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_kind_shape CHECK (
        (
            kind = 'gas_top_up' AND ordinal = 0 AND depends_on_leg_id IS NULL AND
            value_atomic > 0 AND octet_length(calldata) = 0
        ) OR (
            kind = 'token_transfer' AND value_atomic = 0 AND
            octet_length(calldata) = 68 AND (
                (ordinal = 0 AND depends_on_leg_id IS NULL) OR
                (ordinal = 1 AND depends_on_leg_id IS NOT NULL)
            )
        )
    );

-- ── 4. The signed-intent vocabulary ────────────────────────────────────────
ALTER TABLE public.evm_sweep_signed_transaction_intents
    DROP CONSTRAINT ck_evm_sweep_signed_intents_protocol,
    ADD CONSTRAINT ck_evm_sweep_signed_intents_protocol CHECK (
        protocol IN ('evm','tron')
    );

-- ── 5. The address lane mutex forgets the family ───────────────────────────
--
-- Migration 37's body, restated. The advisory-lock KEY is byte-identical, and
-- must stay so through both directions of this migration: an upgrade or a
-- rollback that changed the derivation would run two replicas taking DIFFERENT
-- locks on the same address, and neither would block the other.
CREATE OR REPLACE FUNCTION public.acquire_evm_address_lane_lock(
    checked_blockchain_id UUID,
    checked_address TEXT
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
    lane_namespace TEXT;
    address_pattern TEXT;
    burn_address TEXT;
    folds_case BOOLEAN;
BEGIN
    IF checked_blockchain_id IS NULL OR checked_address IS NULL THEN
        RAISE EXCEPTION 'invalid outbound address lane identity'
            USING ERRCODE = '23514';
    END IF;

    SELECT runtime.namespace
      INTO lane_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = checked_blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'address lane requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;

    IF lane_namespace = 'eip155' THEN
        address_pattern := '^0x[0-9a-f]{40}$';
        burn_address := '0x0000000000000000000000000000000000000000';
        folds_case := TRUE;
    ELSIF lane_namespace = 'tron' THEN
        address_pattern := '^T[1-9A-HJ-NP-Za-km-z]{33}$';
        burn_address := 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb';
        folds_case := FALSE;
    ELSE
        RAISE EXCEPTION 'address lane does not support namespace %', lane_namespace
            USING ERRCODE = '23514';
    END IF;

    IF folds_case AND checked_address <> lower(checked_address) THEN
        RAISE EXCEPTION 'address lane requires the canonical lowercase form on namespace %',
            lane_namespace
            USING ERRCODE = '23514';
    END IF;
    IF checked_address !~ address_pattern OR checked_address = burn_address THEN
        RAISE EXCEPTION 'invalid % address lane identity', lane_namespace
            USING ERRCODE = '23514';
    END IF;

    PERFORM pg_advisory_xact_lock(hashtextextended(
        'evm-outbound-lane:' || checked_blockchain_id::text || ':' || checked_address,
        0
    ));
END;
$$;

-- ── 6. Leg-execution address pairing forgets the family ────────────────────
--
-- Migration 39's body, restated whole. A CREATE OR REPLACE replaces the entire
-- function, so the gas-top-up ordering rule has to come back with it.
CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_session_status TEXT;
    current_item_status TEXT;
    current_reservation_status TEXT;
    current_plan_generation BIGINT;
    current_native_plan_id UUID;
    current_erc20_plan_id UUID;
    plan_source_address TEXT;
    plan_treasury_address TEXT;
    plan_leg_count INTEGER;
    top_up_leg_id UUID;
    settled_top_up_count INTEGER;
    leg_namespace TEXT;
    folds_case BOOLEAN;
BEGIN
    IF NEW.status <> 'queued' OR NEW.max_attempts <> 20 OR
       NEW.lease_owner IS NOT NULL OR NEW.lease_acquired_at IS NOT NULL OR
       NEW.lease_expires_at IS NOT NULL OR NEW.lease_fencing_token <> 0 OR
       NEW.attempt_count <> 0 OR NEW.last_attempt_at IS NOT NULL OR
       NEW.failure_code IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL OR NEW.cancelled_by IS NOT NULL OR
       NEW.cancel_reason_code IS NOT NULL OR NEW.cancelled_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep leg execution must start queued and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT session.status, item.status, reservation.status,
           reservation.plan_generation,
           reservation.native_plan_id, reservation.erc20_plan_id
      INTO current_session_status, current_item_status,
           current_reservation_status, current_plan_generation,
           current_native_plan_id, current_erc20_plan_id
      FROM public.evm_sweep_sessions AS session
      JOIN public.evm_sweep_items AS item
        ON item.id = NEW.evm_sweep_item_id
       AND item.session_id = session.id
       AND item.project_id = session.project_id
       AND item.blockchain_id = session.blockchain_id
       AND item.chain_asset_id = session.chain_asset_id
      JOIN public.evm_sweep_fee_reservations AS reservation
        ON reservation.id = NEW.fee_reservation_id
       AND reservation.evm_sweep_item_id = item.id
       AND reservation.project_id = item.project_id
       AND reservation.blockchain_id = item.blockchain_id
     WHERE session.id = NEW.session_id
       AND session.project_id = NEW.project_id
       AND session.blockchain_id = NEW.blockchain_id
       AND session.chain_asset_id = NEW.chain_asset_id
     FOR SHARE OF session, item, reservation;
    IF NOT FOUND OR current_session_status <> 'planned' OR
       current_item_status <> 'reserved' OR
       current_reservation_status <> 'active' OR
       current_plan_generation IS DISTINCT FROM NEW.plan_generation OR NOT (
           (
               NEW.kind = 'native_transfer' AND
               current_native_plan_id IS NOT DISTINCT FROM NEW.native_plan_id AND
               current_erc20_plan_id IS NULL
           ) OR (
               NEW.kind IN ('token_transfer','gas_top_up') AND
               current_native_plan_id IS NULL AND
               current_erc20_plan_id IS NOT DISTINCT FROM NEW.erc20_plan_id
           )
       ) THEN
        RAISE EXCEPTION 'EVM sweep leg execution must match its active exact reserved plan'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.kind IN ('token_transfer','gas_top_up') THEN
        SELECT runtime.namespace INTO leg_namespace
          FROM public.chain_runtime_identities AS runtime
         WHERE runtime.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution requires a runtime identity for the network'
                USING ERRCODE = '23503';
        END IF;
        IF leg_namespace = 'eip155' THEN
            folds_case := TRUE;
        ELSIF leg_namespace = 'tron' THEN
            folds_case := FALSE;
        ELSE
            RAISE EXCEPTION 'EVM sweep leg execution does not support namespace %', leg_namespace
                USING ERRCODE = '55000';
        END IF;

        SELECT plan.source_address, plan.treasury_address
          INTO plan_source_address, plan_treasury_address
          FROM public.evm_sweep_erc20_plans AS plan
         WHERE plan.id = NEW.erc20_plan_id
           AND plan.blockchain_id = NEW.blockchain_id
         FOR SHARE OF plan;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution references no ERC-20 plan'
                USING ERRCODE = '23503';
        END IF;

        IF NEW.kind = 'token_transfer' AND (
               (CASE WHEN folds_case THEN lower(NEW.source_address)
                     ELSE NEW.source_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_source_address)
                     ELSE plan_source_address END) OR
               (CASE WHEN folds_case THEN lower(NEW.destination_address)
                     ELSE NEW.destination_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_treasury_address)
                     ELSE plan_treasury_address END)
           ) THEN
            RAISE EXCEPTION 'EVM sweep token transfer must run from the planned source to the planned treasury'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.kind = 'gas_top_up' AND (
               (CASE WHEN folds_case THEN lower(NEW.source_address)
                     ELSE NEW.source_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_treasury_address)
                     ELSE plan_treasury_address END) OR
               (CASE WHEN folds_case THEN lower(NEW.destination_address)
                     ELSE NEW.destination_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_source_address)
                     ELSE plan_source_address END)
           ) THEN
            RAISE EXCEPTION 'EVM sweep gas top-up must run from the planned treasury to the planned source'
                USING ERRCODE = '23514';
        END IF;

        SELECT count(*) INTO plan_leg_count
          FROM public.evm_sweep_erc20_plan_legs AS leg
         WHERE leg.erc20_plan_id = NEW.erc20_plan_id
           AND leg.blockchain_id = NEW.blockchain_id;

        IF NEW.kind = 'gas_top_up' AND plan_leg_count <> 2 THEN
            RAISE EXCEPTION 'EVM sweep gas top-up requires a two-leg plan'
                USING ERRCODE = '23514';
        END IF;

        IF NEW.kind = 'token_transfer' AND plan_leg_count = 2 THEN
            SELECT leg.id INTO top_up_leg_id
              FROM public.evm_sweep_erc20_plan_legs AS leg
             WHERE leg.erc20_plan_id = NEW.erc20_plan_id
               AND leg.blockchain_id = NEW.blockchain_id
               AND leg.kind = 'gas_top_up';
            IF top_up_leg_id IS NULL THEN
                RAISE EXCEPTION 'EVM sweep two-leg plan is missing its gas top-up leg'
                    USING ERRCODE = '23514';
            END IF;
            SELECT count(*) INTO settled_top_up_count
              FROM public.evm_sweep_leg_executions AS top_up
             WHERE top_up.erc20_plan_leg_id = top_up_leg_id
               AND top_up.erc20_plan_id = NEW.erc20_plan_id
               AND top_up.blockchain_id = NEW.blockchain_id
               AND top_up.fee_reservation_id = NEW.fee_reservation_id
               AND top_up.status = 'settled';
            IF settled_top_up_count <> 1 THEN
                RAISE EXCEPTION 'EVM sweep token transfer requires its gas top-up to be settled first'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

-- ── 7. The signed intent's replay commitment forgets the blockhash ─────────
CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_signed_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_status TEXT;
    current_fence BIGINT;
    current_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
    allocation_status TEXT;
    allocation_fence BIGINT;
    allocation_owner TEXT;
    allocated_nonce NUMERIC;
    allocated_address TEXT;
BEGIN
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_status, current_fence, current_owner,
           current_lease_expires_at
      FROM public.evm_sweep_leg_executions
     WHERE id = NEW.evm_sweep_leg_execution_id
       AND evm_sweep_item_id = NEW.evm_sweep_item_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR current_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.execution_fencing_token OR
       current_owner IS DISTINCT FROM NEW.signed_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'signed EVM sweep intent was created by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT status, execution_fencing_token, allocated_by, nonce, address
      INTO allocation_status, allocation_fence, allocation_owner,
           allocated_nonce, allocated_address
      FROM public.evm_sweep_nonce_allocations
     WHERE id = NEW.evm_sweep_nonce_allocation_id
       AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR allocation_status <> 'allocated' OR
       allocation_fence IS DISTINCT FROM NEW.execution_fencing_token OR
       allocation_owner IS DISTINCT FROM NEW.signed_by THEN
        RAISE EXCEPTION 'signed EVM sweep intent requires its live immutable nonce allocation'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.protocol_identity ->> 'from_address' IS DISTINCT FROM allocated_address THEN
        RAISE EXCEPTION 'signed sweep protocol identity must match its allocated source address'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.protocol = 'evm' THEN
        IF allocated_nonce IS NULL THEN
            RAISE EXCEPTION 'an EVM sweep intent requires an allocated nonce'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.protocol_identity ->> 'nonce' IS DISTINCT FROM allocated_nonce::text THEN
            RAISE EXCEPTION 'signed EVM sweep protocol identity must match its allocated nonce'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.protocol = 'tron' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a Tron sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.protocol_identity ->> 'ref_block_number' IS NULL OR
           NEW.protocol_identity ->> 'expiration_ms' IS NULL THEN
            RAISE EXCEPTION 'a Tron sweep intent must pin its reference block and expiration'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported sweep intent protocol %', NEW.protocol
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
