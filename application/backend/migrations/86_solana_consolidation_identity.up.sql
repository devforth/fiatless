-- Migration 86 — the shared sweep schema learns a Solana identity.
--
-- Solana consolidation is one of two lanes the v1 re-audit records as Missing,
-- and without it a Solana treasury is never refilled, so Solana can never pay
-- out. A first attempt at the lane was rejected, and its FIRST rejection reason
-- was that this half had not been done: acquire_evm_address_lane_lock -- the
-- mutex every sweep reservation takes -- still hard-refused the namespace, so
-- no amount of Go could have reserved a Solana item.
--
-- This migration does the identity half and nothing else. "Identity" means the
-- facts that are true about Solana regardless of how the worker is built:
--
--   1. A Solana address is a base58 pubkey, compared EXACTLY (never folded).
--   2. A Solana transaction id is a 64-byte signature, so its 0x-hex spelling
--      in this deployment is 128 characters, not 64.
--   3. A Solana fee is a flat lamport cap with no gas dimension.
--   4. A Solana transaction carries no account nonce; its replay protection is
--      a recent blockhash plus that blockhash's last valid block height.
--
--   5. A Solana transaction names its FEE PAYER separately from the accounts it
--      acts on. The treasury can therefore pay for a transfer the deposit
--      wallet authorises, in one atomic transaction carrying two signatures.
--      That removes the gas top-up leg entirely on this chain: there is no
--      funding transfer, no second fee, and no permanent native dust left
--      behind in a deposit address to pay for its own next sweep.
--
-- Consequence 5 is why two money-shape CHECKs change here and not only the
-- address ones. A Tron or EVM sweep pays its fee OUT OF THE BALANCE IT MOVES, so
-- `balance_ceiling = retain + maximum_fee + amount` is an identity there. On
-- Solana the fee leaves a different account, so that identity is false and
-- forcing it would strand exactly `maximum_fee` lamports in every deposit
-- address forever -- the dust this design exists to avoid.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 86 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Sessions FIRST, before anything reaches an execution table.
--
-- Every ALTER below takes ACCESS EXCLUSIVE on its own table anyway; taking them
-- here, in one statement, is what fixes the ORDER. A live queue writer holds
-- chain policy in RowShare and then reaches into the execution tables through
-- its insert trigger, so a schema change that grabs an execution table before
-- evm_sweep_sessions closes that cycle and is killed as a deadlock rather than
-- waiting cleanly. The catalogue loop below visits tables in alphabetical order,
-- which reaches evm_sweep_balance_observations first -- so without this line the
-- ordering would be decided by a table name.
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

-- ── 1. Addresses become a three-shape union with ONE exclusion list ─────────
--
-- Migrations 34 and 36 wrote each arm carrying its own burn exclusion:
--
--     (col ~ '^0x…{40}$'  AND col <> '0x00…00') OR
--     (col ~ '^T…{33}$'   AND col <> 'T9yD14…')
--
-- That shape is a trap the moment a THIRD arm is added, because Solana's
-- address alphabet SUBSUMES Tron's: base58 includes 'T', and 34 characters sits
-- inside any plausible Solana length band. A Solana arm written the same way
-- would satisfy the whole constraint for the Tron burn address that the Tron arm
-- had just refused -- deleting Tron's burn exclusion silently, with every
-- existing test still green because each arm still reads correct in isolation.
--
-- So the exclusions are HOISTED: the shapes OR together, and every burn address
-- is AND'ed against the result. Adding a fourth chain can no longer delete a
-- third chain's exclusion.
--
-- The Tron arm is kept even though the Solana arm subsumes it. It is redundant
-- as a predicate and load-bearing as documentation, and
-- internal/repositories/sweep_non_evm_fee_model_test.go and
-- sweep_expired_unsent_exit_test.go both read these definitions and require the
-- literal '^T[1-9A-HJ-NP-Za-km-z]{33}$' to still be present.
--
-- THE SOLANA LOWER BOUND IS 35, NOT 32, AND THAT IS DELIBERATE.
--
-- A 32-byte value base58-encodes to 32..44 characters, so 32 is the honest
-- mathematical floor. It is not the right floor here, for two reasons that point
-- the same way:
--
--   * Nothing this system stores can be shorter than 35. A 32-byte value needs
--     its top 57 bits zero to encode in fewer than 35 characters; an ed25519
--     public key, an associated token account and a mint are all effectively
--     uniform over 2^256, so that is a 2^-57 event. The values that ARE short
--     are the '1'-padded system constants -- the all-zero pubkey
--     '11111111111111111111111111111111' is exactly 32 -- and this constraint
--     must refuse those anyway.
--   * A {32,44} arm would admit a 33-character base58 string, which is a
--     TRUNCATED Tron address. evm_account_nonce_states' shape check exists
--     partly to catch exactly that, and a length band that overlaps Tron's makes
--     "this is a malformed Tron address" and "this is a Solana address"
--     indistinguishable to every CHECK in the schema.
--
-- Two Solana exclusions, not one. The all-zero pubkey is what an uninitialised
-- Pubkey serialises to -- the value a BUG produces -- and the incinerator is
-- where funds go to be provably unrecoverable. The first is already refused by
-- the length band; it is listed anyway so that relaxing the band later cannot
-- silently readmit it.
--
-- Discovery is from the catalogue, not a hand-written table list. The rejected
-- attempt covered 16 of what it believed were 19 constraints; the real count is
-- 20, and the 20th (evm_account_nonce_states) is on a table whose name does not
-- start with evm_sweep. A list would have missed it in exactly the same way; it
-- is widened by name immediately after this loop, and the loop's count assertion
-- stays at 19 precisely so that the twentieth cannot hide inside a total.
DO $migration86_addresses$
DECLARE
    target RECORD;
    address_column TEXT;
    extra_clause TEXT;
    widened INTEGER := 0;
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
               LIKE '%T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb%'
         ORDER BY relation.relname, constraint_row.conname
    LOOP
        -- The column is read out of the definition rather than parsed from the
        -- constraint NAME: one of these names is truncated at 63 characters
        -- (ck_evm_sweep_erc20_balance_observations_token_contract_address_) and
        -- reconstructing a column from a truncated identifier silently yields
        -- the wrong column.
        address_column := (regexp_match(
            target.definition,
            '\(([a-z_]+) ~ ''\^0x\[0-9a-f\]\{40\}\$'''))[1];
        IF address_column IS NULL THEN
            RAISE EXCEPTION 'migration 86 cannot identify the address column of %.%',
                target.table_name, target.constraint_name
                USING ERRCODE = '23514';
        END IF;

        -- Three of these constraints carry a second, unrelated clause:
        -- `destination_address <> source_address`, the rule that stops a sweep
        -- paying a fee to move money to itself. It lives in the same expression
        -- as the shapes, which is precisely why a regex widening eats it -- and
        -- the rejected attempt's schema test missed all three.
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
        widened := widened + 1;
    END LOOP;

    -- Nineteen, not twenty: evm_account_nonce_states is excluded by the
    -- relname filter above and by the note at the head of this file. A count
    -- assertion is what turns "the loop found nothing" -- the failure mode of
    -- every catalogue-driven migration -- into a refusal instead of a no-op
    -- that reports success.
    IF widened <> 19 THEN
        RAISE EXCEPTION
            'migration 86 expected 19 sweep address shapes to widen, found %', widened
            USING ERRCODE = '23514';
    END IF;
END;
$migration86_addresses$;

-- The twentieth. evm_account_nonce_states is the PARENT of
-- evm_sweep_nonce_allocations and upsertPreparationNonceState writes it FIRST on
-- the signing path, so a Solana sweep that got past every check above would still
-- have died on its very first insert -- inside the transaction that had already
-- resolved a signing key. That is exactly how the Tron lane failed
-- (internal/repositories/nonce_state_tron_shape_test.go is that regression).
--
-- It is widened by name rather than by the loop because its two arms are written
-- the OTHER way round: migration 8 put each burn exclusion inside its own arm.
-- Hoisting them is not cosmetic here either -- it is the same subsumption trap,
-- and this table is shared with the withdrawal lane.
--
-- The Solana floor of 35 is what keeps that file's guards intact. Its refused
-- set includes a 33-character "truncated Tron address" and a 34-character
-- lowercased one, and both stay refused: the Tron arm is exactly 34 characters
-- and the Solana arm starts at 35, so the two length bands do not overlap at all
-- and no malformed Tron address can enter through the Solana door.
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

-- ── 2. A transaction id may be a 64-byte signature ─────────────────────────
--
-- Every hash CHECK on this lane reads `^0x[0-9a-f]{64}$`, which is 32 bytes: an
-- EVM transaction hash, a Tron transaction id, a block hash on any of the three.
-- A Solana transaction is identified by its FIRST SIGNATURE, which is 64 bytes,
-- so its spelling in this deployment (internal/chainsync/solana/decoder.go
-- normalises every identifier to 0x-hex) is 128 characters.
--
-- BLOCK hashes are untouched and must stay untouched: a Solana blockhash is 32
-- bytes like everyone else's, so the fee anchors and observation block hashes
-- already accept it. Widening those too would admit a signature where a block
-- hash belongs.
DO $migration86_hashes$
DECLARE
    target RECORD;
    widened INTEGER := 0;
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
        IF NOT EXISTS (
            SELECT 1
              FROM pg_constraint AS constraint_row
              JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
             WHERE relation.relname = target.table_name
               AND constraint_row.conname = target.constraint_name
        ) THEN
            RAISE EXCEPTION 'migration 86 found no %.%',
                target.table_name, target.constraint_name
                USING ERRCODE = '23514';
        END IF;
        EXECUTE format(
            'ALTER TABLE public.%I DROP CONSTRAINT %I',
            target.table_name, target.constraint_name);
        -- TWO EXPLICIT ARMS, not one alternation inside the character-count.
        --
        -- `^0x([0-9a-f]{64}|[0-9a-f]{128})$` means exactly the same thing and is
        -- the wrong way to write it here: internal/repositories'
        -- TestSweepHashesStayOnOneSpelling reads these definitions and requires
        -- the literal `^0x[0-9a-f]{64}` to still be present, because that is how
        -- it proves no BARE-hex alternative was smuggled in beside the prefixed
        -- one. Written as an alternation the literal disappears and a real guard
        -- against two spellings of one identity goes with it.
        EXECUTE format(
            'ALTER TABLE public.%I ADD CONSTRAINT %I CHECK ('
            || 'tx_hash ~ ''^0x[0-9a-f]{64}$'' OR '
            || 'tx_hash ~ ''^0x[0-9a-f]{128}$'')',
            target.table_name, target.constraint_name);
        widened := widened + 1;
    END LOOP;
    IF widened <> 3 THEN
        RAISE EXCEPTION 'migration 86 expected 3 tx-hash shapes to widen, found %', widened
            USING ERRCODE = '23514';
    END IF;
END;
$migration86_hashes$;

-- The broadcast attempt's provider_reference is the same identifier read back
-- from the node, and it lives inside the result-shape constraint rather than in
-- one of its own. The other two arms are restated byte-for-byte from migration
-- 26; only the 'accepted' arm's regex changes.
ALTER TABLE public.evm_sweep_broadcast_attempts
    DROP CONSTRAINT ck_evm_sweep_broadcast_attempts_result,
    ADD CONSTRAINT ck_evm_sweep_broadcast_attempts_result CHECK (
        (
            status = 'started' AND completed_at IS NULL AND
            provider_reference IS NULL AND safe_error_code IS NULL
        ) OR (
            status = 'accepted' AND completed_at IS NOT NULL AND (
                provider_reference ~ '^0x[0-9a-f]{64}$' OR
                provider_reference ~ '^0x[0-9a-f]{128}$'
            ) AND
            safe_error_code IS NULL
        ) OR (
            status IN ('rejected','ambiguous') AND completed_at IS NOT NULL AND
            provider_reference IS NULL AND
            safe_error_code ~ '^[a-z][a-z0-9_]{0,99}$'
        )
    );

-- ── 3. A flat lamport fee ──────────────────────────────────────────────────
--
-- Solana prices a transaction as a per-signature base fee plus an optional
-- compute-unit priority fee, all in lamports. There is no gas limit and no price
-- to multiply, so the shape is the one migration 34 already built for Tron: the
-- database stops asserting a decomposition it cannot verify and keeps asserting
-- the money invariant -- the cap is positive, and (via ck_..._outcome, which is
-- deliberately untouched here for the same reason migration 34 left it alone)
-- the plan's amount accounts for it.
--
-- It is a NEW mode rather than a reuse of 'tron_resource'. These rows are
-- immutable evidence of how a fee was quoted, and calling a Solana lamport cap a
-- Tron resource cap would be a lie that no later reader could unpick.
ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_mode,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_mode CHECK (
        fee_mode IN ('none','legacy','eip1559','tron_resource','solana_lamports')
    );

ALTER TABLE public.evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_mode,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_mode CHECK (
        fee_mode IN ('legacy','eip1559','tron_resource','solana_lamports')
    );

-- The four existing arms are restated byte-for-byte from migration 34. A CHECK
-- has no ALTER, so the whole body is rewritten, and dropping an arm here is
-- invisible until a plan of that mode is next inserted.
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
            -- Solana. The anchor is a canonical BLOCK hash, 32 bytes on this
            -- chain like every other, so the 64-character form is correct here
            -- and the 128-character signature form would be wrong.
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
        ) OR (
            fee_mode = 'solana_lamports' AND fee_observed_base_fee_atomic = 0 AND
            gas_limit = 0 AND legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic = 0 AND max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic > 0
        )
    );

-- ── 3b. The fee does not come out of the money being swept ─────────────────
--
-- ck_evm_sweep_native_plans_outcome asserts, for a transfer,
--
--     balance_ceiling = retain + maximum_fee + amount
--
-- which is an accounting identity on EVM and Tron: the address that signs is the
-- address that pays, so whatever the fee costs is unavailable to sweep. On
-- Solana the fee payer is a SEPARATE account named by the transaction -- the
-- treasury -- so the deposit address's whole balance is available and the fee
-- leaves somewhere else entirely.
--
-- Keeping the old identity would not merely be inaccurate. It would force every
-- Solana plan to leave exactly `maximum_fee` lamports behind in the deposit
-- address, on every sweep, forever: dust that no later sweep can collect because
-- collecting it would again have to leave the same amount behind. The whole
-- reason a Solana sweep needs no funding leg is that this does not have to
-- happen.
--
-- The arm is keyed on fee_mode, not on a namespace lookup. A CHECK cannot query
-- another table, and fee_mode is already the column that records how this row's
-- fee was quoted -- so the two facts stay in one row and cannot drift.
--
-- The other three arms are restated byte-for-byte. `fee_mode <> 'none'` on the
-- original transfer arm becomes an explicit exclusion of the Solana mode too,
-- because otherwise a Solana plan would satisfy BOTH arms and the arithmetic one
-- would silently become optional for it.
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
            fee_mode NOT IN ('none','solana_lamports') AND amount_atomic > 0 AND
            balance_ceiling_atomic = retain_amount_atomic + maximum_fee_atomic +
                                     amount_atomic
        ) OR (
            -- The fee is real and still asserted -- ck_..._fee_shape requires
            -- maximum_fee_atomic > 0 on this mode. It is simply not subtracted
            -- from what the deposit address gives up, because it is not paid
            -- from there.
            outcome = 'native_transfer' AND balance_ceiling_atomic > 0 AND
            fee_mode = 'solana_lamports' AND amount_atomic > 0 AND
            balance_ceiling_atomic = retain_amount_atomic + amount_atomic
        )
    );

-- ── 3c. An SPL transfer's instruction data is ten bytes ────────────────────
--
-- 68 is the length of the ERC-20/TRC-20 `transfer(address,uint256)` ABI
-- encoding: a 4-byte selector and two 32-byte words. An SPL TransferChecked
-- instruction is a 1-byte discriminator, a little-endian u64 amount and a 1-byte
-- decimals field: ten bytes.
--
-- TransferChecked rather than Transfer, and that is what pins the length: the
-- CLUSTER re-derives the mint's decimals and refuses the instruction if they
-- disagree with the ones signed. The plan's amount was computed with a scale
-- from the asset allowlist, so this is the chain checking that arithmetic
-- against the mint itself.
--
-- The length is a set rather than a per-family branch because a CHECK cannot
-- reach chain_runtime_identities. What actually pins the bytes per family is not
-- this constraint: it is calldata_digest, plus the builder re-encoding the
-- instruction from the plan's own amount and destination and refusing to sign
-- when the two differ.
--
-- The gas_top_up arm is restated byte-for-byte and stays at zero calldata. A
-- Solana plan never has one: the treasury pays as fee payer inside the same
-- transaction, so there is nothing to fund in advance.
ALTER TABLE public.evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_kind_shape,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_kind_shape CHECK (
        (
            kind = 'gas_top_up' AND ordinal = 0 AND depends_on_leg_id IS NULL AND
            value_atomic > 0 AND octet_length(calldata) = 0
        ) OR (
            kind = 'token_transfer' AND value_atomic = 0 AND
            octet_length(calldata) IN (10, 68) AND (
                (ordinal = 0 AND depends_on_leg_id IS NULL) OR
                (ordinal = 1 AND depends_on_leg_id IS NOT NULL)
            )
        )
    );

-- ── 4. The signed-intent protocol vocabulary ───────────────────────────────
--
-- This column speaks a DIFFERENT vocabulary from chain_runtime_identities:
-- migration 35 spells the EVM family 'evm' here and 'eip155' there. Solana is
-- spelled the same in both, which is convenient and is exactly why the
-- difference has to be stated rather than assumed -- see sweepIntentProfile in
-- internal/evmsweep/settlement.go, which exists only because of that mismatch.
ALTER TABLE public.evm_sweep_signed_transaction_intents
    DROP CONSTRAINT ck_evm_sweep_signed_intents_protocol,
    ADD CONSTRAINT ck_evm_sweep_signed_intents_protocol CHECK (
        protocol IN ('evm','tron','solana')
    );

-- ── 5. The address lane mutex learns the family ────────────────────────────
--
-- THIS IS THE ONE THAT MATTERS. acquire_evm_address_lane_lock is what stops a
-- withdrawal and a sweep signing from the same address at once. Its ELSE arm
-- fails closed, so before this change every Solana reservation aborted with
-- 23514 'address lane does not support namespace solana' -- which reads as a
-- validation bug, not as "this chain was never admitted".
--
-- The eip155 and tron arms and the advisory-lock KEY are restated byte-for-byte
-- from migration 37. The key especially: an advisory lock is a mutex only
-- between callers that compute the same key, so changing its derivation means a
-- rolling deploy runs two replicas taking DIFFERENT locks on the same address
-- and neither blocks the other. Short window, silent failure, two signers on one
-- address.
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
    -- Exactly one, not "at least one". A blockchain carrying two runtime
    -- identities has no single family, and picking either would decide the
    -- address fold -- and therefore the lock key -- by row order.
    IF NOT FOUND THEN
        RAISE EXCEPTION 'address lane requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;

    -- The same facts the Go ProtocolProfile carries. They are restated here
    -- rather than read from a table because this function must keep working
    -- during a migration that has not yet populated such a table, and because
    -- an advisory-lock helper that could fail on a missing config row would take
    -- no lock at all -- which reads as success.
    IF lane_namespace = 'eip155' THEN
        address_pattern := '^0x[0-9a-f]{40}$';
        burn_address := '0x0000000000000000000000000000000000000000';
        folds_case := TRUE;
    ELSIF lane_namespace = 'tron' THEN
        address_pattern := '^T[1-9A-HJ-NP-Za-km-z]{33}$';
        burn_address := 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb';
        folds_case := FALSE;
    ELSIF lane_namespace = 'solana' THEN
        -- base58, compared exactly. The 35-character floor is the same one the
        -- CHECK constraints above use, and it is what makes the all-zero pubkey
        -- '11111111111111111111111111111111' unreachable here on shape alone;
        -- burn_address therefore carries the incinerator, the other address a
        -- sweep must never name.
        address_pattern := '^[1-9A-HJ-NP-Za-km-z]{35,44}$';
        burn_address := '1nc1nerator11111111111111111111111111111111';
        folds_case := FALSE;
    ELSE
        -- Fail closed. An unknown family must not fall through to taking a lock
        -- on an unvalidated string: that would grant the lane to a caller whose
        -- address nothing has checked.
        RAISE EXCEPTION 'address lane does not support namespace %', lane_namespace
            USING ERRCODE = '23514';
    END IF;

    -- The caller must pass the canonical stored form. This is a stricter check
    -- than folding here would be, and deliberately so: if this function folded
    -- silently, a caller passing a checksummed EVM address would take the right
    -- lock while writing the unfolded form into its own rows, and the mismatch
    -- would surface much later as a row that matches no lane.
    IF folds_case AND checked_address <> lower(checked_address) THEN
        RAISE EXCEPTION 'address lane requires the canonical lowercase form on namespace %',
            lane_namespace
            USING ERRCODE = '23514';
    END IF;
    IF checked_address !~ address_pattern OR checked_address = burn_address THEN
        RAISE EXCEPTION 'invalid % address lane identity', lane_namespace
            USING ERRCODE = '23514';
    END IF;

    -- The key is BYTE-IDENTICAL to migration 25's. Do not add the namespace to
    -- it, however tempting: an advisory lock is only a mutex between callers that
    -- compute the same key, so changing the derivation means that during a
    -- rolling deploy a replica on the old code and one on the new code take
    -- DIFFERENT locks on the same address and neither blocks the other. The
    -- window is short and the failure is silent -- two signers on one address --
    -- which is the worst combination available.
    --
    -- The namespace would add nothing anyway: checked_blockchain_id already
    -- scopes the key to one network, and a network has exactly one runtime
    -- identity, so two families can never share a key.
    PERFORM pg_advisory_xact_lock(hashtextextended(
        'evm-outbound-lane:' || checked_blockchain_id::text || ':' || checked_address,
        0
    ));
END;
$$;

-- ── 6. Leg-execution address pairing learns the family ─────────────────────
--
-- Migration 39's version fails closed on any namespace it does not name, so a
-- Solana SPL leg execution would be refused with 55000 at INSERT. Everything
-- except the three added lines is restated from migration 39 unchanged: a
-- CREATE OR REPLACE replaces the WHOLE body, and this function carries the
-- gas-top-up ordering rule that stops a token transfer being signed against a
-- source the top-up never funded.
--
-- Solana folds no case, for the same reason Tron does not: two base58 strings
-- differing only in case are two different accounts, and this pairing is what
-- binds a token leg to the deposit key and a top-up leg to the treasury key.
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
        -- The family decides whether addresses compare case-insensitively.
        -- Migration 33 case-folded BOTH sides, which is symmetric and so still
        -- matched -- but it made the comparison case-INSENSITIVE on base58check,
        -- where two addresses differing only in case are two different
        -- addresses. This pairing is what stops a token leg being signed by the
        -- treasury key and a top-up by the deposit key, so it must mean exactly
        -- what it says.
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
        ELSIF leg_namespace = 'solana' THEN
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

        -- The address pairing the dropped foreign key used to enforce, now
        -- branched by kind. A token transfer moves the token from the source
        -- to the treasury; a gas top-up moves native the other way.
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

        -- A single-leg plan has no top-up, so a top-up execution against it
        -- would be funding nobody's shortfall. A Solana SPL plan is always
        -- single-leg: a Solana transaction names its fee payer separately from
        -- the accounts it acts on, so the treasury pays for a transfer the
        -- deposit wallet authorises in ONE transaction with two signatures, and
        -- there is nothing to top up.
        IF NEW.kind = 'gas_top_up' AND plan_leg_count <> 2 THEN
            RAISE EXCEPTION 'EVM sweep gas top-up requires a two-leg plan'
                USING ERRCODE = '23514';
        END IF;

        -- Ordering. The token transfer spends the gas the top-up delivers, so
        -- it may not be created until that top-up has actually landed and
        -- settled. Anything weaker sends a transaction the source cannot pay
        -- for: it reverts, the fee is spent, and nothing is swept.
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

-- ── 7. The signed intent's replay commitment ───────────────────────────────
--
-- Migration 35's version fails closed on any protocol it does not name.
-- Everything except the added arm is restated from it unchanged.
--
-- Solana's replay protection is neither a nonce nor an expiry timestamp: a
-- transaction names a RECENT BLOCKHASH, and the cluster refuses it once that
-- blockhash has left the ~150-slot window. So the pinned evidence is the
-- blockhash plus the last block height at which it is still valid, and that pair
-- is what later proves a non-inclusion is permanent rather than pending. Without
-- both, a crashed-after-send attempt can never be terminalised, and its fee hold
-- stays active forever.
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
    -- Restated verbatim from migration 26. A CREATE OR REPLACE replaces the
    -- WHOLE body, so omitting this half would silently delete the guard that
    -- refuses an intent created by a stale, expired or non-signing worker.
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
        -- Tron's replay protection is the reference block plus the expiration,
        -- so those are what must be pinned into the signed evidence.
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
        -- The recent blockhash is the replay fence AND the expiry clock. The
        -- last valid block height is what makes non-inclusion PROVABLE rather
        -- than merely unobserved, which is the only evidence that can release a
        -- fee hold without a node round trip.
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
