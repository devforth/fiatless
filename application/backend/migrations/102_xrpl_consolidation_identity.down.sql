-- Migration 102 rollback — the shared sweep schema forgets XRPL.
--
-- It restores migration 86's state exactly, and it REFUSES rather than
-- truncating if any XRPL sweep row already exists. A rollback that dropped the
-- vocabulary out from under live evidence would leave a signed intent whose
-- protocol no trigger admits: the next unrelated write to that lane would raise,
-- naming neither the row nor this rollback.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 102 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Refuse while XRPL sweep evidence exists.
--
-- Every ADD CONSTRAINT below validates existing rows, so a live XRPL row would
-- abort this transaction anyway -- with a constraint name and no explanation of
-- which rollback produced it. Saying it here turns that into an operator-readable
-- refusal naming the count and the reason.
--
-- Unlike migration 86's guard, ADDRESSES here are NOT self-refusing. A Solana
-- address is 35 to 44 base58 characters and no migration-34 arm matches that
-- band, so 86 could rely on the restored CHECK to reject one. XRPL's band is
-- 25 to 35 and OVERLAPS Solana's at 35, so a 35-character XRPL address would
-- pass the restored Solana arm and survive this rollback silently -- in a
-- constraint that no longer admits the other ten lengths. The two fee-mode
-- counts and the intent protocol are what identify an XRPL sweep row
-- unambiguously, and they are checked here rather than left to a shape.
DO $migration102_down_guard$
DECLARE
    live BIGINT;
BEGIN
    SELECT count(*) INTO live
      FROM public.evm_sweep_signed_transaction_intents
     WHERE protocol = 'xrpl';
    IF live > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 102: % signed sweep intents are XRPL', live
            USING ERRCODE = '55000';
    END IF;
    SELECT count(*) INTO live
      FROM public.evm_sweep_native_plans
     WHERE fee_mode = 'xrpl_drops';
    IF live > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 102: % native sweep plans are priced in drops', live
            USING ERRCODE = '55000';
    END IF;
    SELECT count(*) INTO live
      FROM public.evm_sweep_items AS item
      JOIN public.chain_runtime_identities AS runtime
        ON runtime.blockchain_id = item.blockchain_id
       AND runtime.namespace = 'xrpl';
    IF live > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 102: % sweep items are enrolled on XRPL networks', live
            USING ERRCODE = '55000';
    END IF;
END;
$migration102_down_guard$;

-- evm_sweep_sessions FIRST, before any other sweep relation.
--
-- This is the lock ORDER every sweep migration takes, up and down alike, and it
-- is not a formality: a live queue writer holds chain policy in RowShare and
-- reaches the execution tables through its insert trigger, so a downgrade that
-- grabbed a sweep relation before the sessions table would close that cycle and
-- be killed as a deadlock rather than waiting cleanly.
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

-- ── 1. Addresses go back to three arms and four exclusions ─────────────────
--
-- Discovery is keyed on the XRPL ACCOUNT_ZERO literal this migration added, so
-- this rollback restores exactly the constraints the up widened -- no more and
-- no fewer -- and the count assertion refuses a silent no-op.
DO $migration102_down_addresses$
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
               LIKE '%rrrrrrrrrrrrrrrrrrrrrhoLvTp%'
         ORDER BY relation.relname, constraint_row.conname
    LOOP
        address_column := (regexp_match(
            target.definition,
            '\(([a-z_]+) ~ ''\^0x\[0-9a-f\]\{40\}\$'''))[1];
        IF address_column IS NULL THEN
            RAISE EXCEPTION 'migration 102 rollback cannot identify the address column of %.%',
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
            || ' OR %I ~ ''^T[1-9A-HJ-NP-Za-km-z]{33}$'''
            || ' OR %I ~ ''^[1-9A-HJ-NP-Za-km-z]{35,44}$'''
            || ') AND %I <> ''0x0000000000000000000000000000000000000000'''
            || ' AND %I <> ''T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'''
            || ' AND %I <> ''11111111111111111111111111111111'''
            || ' AND %I <> ''1nc1nerator11111111111111111111111111111111'''
            || '%s)',
            target.table_name, target.constraint_name,
            address_column, address_column, address_column,
            address_column, address_column, address_column, address_column,
            extra_clause);
        restored := restored + 1;
    END LOOP;

    IF restored <> 19 THEN
        RAISE EXCEPTION
            'migration 102 rollback expected 19 sweep address shapes, found %', restored
            USING ERRCODE = '23514';
    END IF;
END;
$migration102_down_addresses$;

-- Migration 86's form, restated.
ALTER TABLE public.evm_account_nonce_states
    DROP CONSTRAINT ck_evm_account_nonce_states_address,
    ADD CONSTRAINT ck_evm_account_nonce_states_address CHECK (
        (
            address ~ '^0x[0-9a-f]{40}$' OR
            address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' OR
            address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$'
        ) AND address <> '0x0000000000000000000000000000000000000000'
          AND address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'
          AND address <> '11111111111111111111111111111111'
          AND address <> '1nc1nerator11111111111111111111111111111111'
    );

-- ── 2. The drops fee mode goes away ────────────────────────────────────────
--
-- The shape is dropped before the vocabulary: a mode still named by a shape arm
-- whose enum no longer admits it is a dead arm nothing can reach, and leaving
-- one behind is how a later reader concludes the mode still exists.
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
        ) OR (
            fee_mode = 'solana_lamports' AND fee_policy IN ('slow','normal','fast') AND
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

ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_mode,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_mode CHECK (
        fee_mode IN ('none','legacy','eip1559','tron_resource','solana_lamports')
    );

-- ── 3. The signed-intent vocabulary ────────────────────────────────────────
ALTER TABLE public.evm_sweep_signed_transaction_intents
    DROP CONSTRAINT ck_evm_sweep_signed_intents_protocol,
    ADD CONSTRAINT ck_evm_sweep_signed_intents_protocol CHECK (
        protocol IN ('evm','tron','solana')
    );

-- ── 4. The address lane mutex forgets the family ───────────────────────────
--
-- Migration 86's body, restated. The advisory-lock KEY is byte-identical, and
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
    ELSIF lane_namespace = 'solana' THEN
        address_pattern := '^[1-9A-HJ-NP-Za-km-z]{35,44}$';
        burn_address := '1nc1nerator11111111111111111111111111111111';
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

-- ── 5. The account lane's allowlist forgets the family ─────────────────────
--
-- Migration 96's body, restated. It stays an allowlist in both directions.
CREATE OR REPLACE FUNCTION validate_evm_nonce_state_network()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    chain_code TEXT;
BEGIN
    SELECT chain.code
      INTO chain_code
      FROM blockchains blockchain
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE blockchain.id = NEW.blockchain_id;
    IF NOT FOUND OR NOT (
        chain_code IN ('ethereum', 'bsc', 'tron', 'solana') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        chain_code ~ '^tron-[a-z0-9-]+$' OR
        chain_code ~ '^solana-[a-z0-9-]+$'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires a supported EVM, Tron or Solana network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- ── 6. The signed intent's replay commitment forgets the sequence ──────────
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
    ELSIF NEW.protocol = 'solana' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a Solana sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.protocol_identity ->> 'recent_blockhash' IS NULL OR
           NEW.protocol_identity ->> 'last_valid_block_height' IS NULL THEN
            RAISE EXCEPTION 'a Solana sweep intent must pin its recent blockhash and last valid block height'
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
