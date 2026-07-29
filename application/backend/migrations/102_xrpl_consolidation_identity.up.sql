-- Migration 102 — the shared sweep schema learns an XRPL identity.
--
-- XRPL consolidation does not exist, so an XRPL treasury is never refilled and
-- XRPL can never pay out on mainnet. This migration does the IDENTITY half and
-- nothing else, in the same sense migration 86 did it for Solana: the facts that
-- are true about the XRP Ledger regardless of how the worker is built.
--
--   1. An XRPL classic address is a base58check AccountID, compared EXACTLY.
--      It starts with 'r' and is 25 to 35 characters long.
--   2. An XRPL transaction id is 32 bytes, so its 0x-hex spelling here is 64
--      characters -- the same as everybody else's, which is why NO hash CHECK
--      changes below and TestSweepHashesStayOnOneSpelling stays green.
--   3. An XRPL fee is a flat DROPS cap. There is no gas limit and no price to
--      multiply, so the shape is the one migrations 34 and 86 already built for
--      Tron and Solana.
--   4. An XRPL transaction carries a per-account SEQUENCE and a
--      LastLedgerSequence. Neither is the shared nonce column: migration 35's
--      trigger assigns a nonce only to an address matching '^0x[0-9a-f]{40}$',
--      so an r-address allocation is NULL by construction, and the two real
--      values live in migration 103's typed sidecar exactly as Tron's reference
--      block and Solana's blockhash horizon do.
--
--   5. THE FEE COMES OUT OF THE BALANCE BEING SWEPT, and that is why NO money
--      shape changes here. The deposit account signs its own Payment and burns
--      its own fee, so `balance_ceiling = retain + maximum_fee + amount` -- the
--      identity migration 86 had to carve an exception out of for Solana -- is
--      TRUE on XRPL. ck_evm_sweep_native_plans_outcome's transfer arm already
--      reads `fee_mode NOT IN ('none','solana_lamports')`, which admits
--      'xrpl_drops' unchanged.
--
--      That identity is load-bearing for something specific. XRPL's RESERVE --
--      the XRP an account may never spend while it owns objects, one increment
--      per trust line -- rides in retain_amount_atomic. So "never move XRP below
--      the reserve" is not a separate rule bolted on beside the arithmetic; it
--      IS the arithmetic, and migration 103 adds the trigger that refuses a plan
--      whose retain does not cover the reserve its own observation recorded.
--
-- # What is deliberately NOT here
--
-- The erc20 leg tables learn nothing. An XRPL issued currency is
-- amount_model = 'xrpl_decimal' with decimals IS NULL -- migration 92's trigger
-- enforces exactly that -- while every sweep selector in internal/evmsweep
-- requires amount_model = 'atomic_integer' AND decimals BETWEEN 0 AND 255. An
-- issued currency therefore cannot be enrolled as a sweep item at all, and
-- adding 'xrpl_drops' to ck_evm_sweep_erc20_plan_legs_fee_mode would create
-- vocabulary with no writer -- the exact defect this project has recorded twice
-- (signer bindings, sweep_enabled). Issued-currency consolidation is a scale
-- problem before it is a schema problem, and it gets its own migration when the
-- engine can carry an amount that has no fixed scale.
--
-- validate_new_evm_sweep_leg_execution likewise learns nothing. Its namespace
-- branch is reached only for kind IN ('token_transfer','gas_top_up'), and an
-- XRPL consolidation is a native_transfer, so an 'xrpl' arm there would be an
-- unreachable guard nothing could prove.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 102 must run as fiatless_schema_owner, got %', current_user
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
-- which reaches evm_sweep_balance_observations first.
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

-- ── 1. Addresses gain a fourth shape, exclusions still hoisted ──────────────
--
-- Migration 86 hoisted every burn exclusion out of its arm for a reason that
-- applies again here, harder: base58 alphabets overlap, so an arm written with
-- its own exclusion inside it silently deletes another arm's exclusion the
-- moment a wider arm is added. The exclusions stay AND'ed against the whole
-- union, and two XRPL constants join the list.
--
-- THE XRPL AND SOLANA BANDS OVERLAP AT EXACTLY 35 CHARACTERS, AND THAT IS FINE.
--
-- Migration 86 chose a Solana floor of 35 specifically so it would not overlap
-- Tron's exactly-34. It cannot do the same trick against XRPL: an XRPL classic
-- address is 25 to 35 characters -- 'r' plus 24 to 34 -- and 33 to 35 is the
-- common case, so the two bands genuinely meet at 35. There is no length that
-- separates them, and inventing one would refuse real XRPL accounts.
--
-- The overlap is harmless because this constraint is a SHAPE backstop, not a
-- family selector. Nothing decides which chain a row belongs to by matching it
-- against these arms: chain_runtime_identities.blockchain_id does, and
-- acquire_evm_address_lane_lock below and internal/evmsweep's ProtocolProfile
-- both read the namespace and then apply exactly one pattern. What this CHECK
-- has to guarantee is that no row carries a string that is not an address on
-- ANY supported chain, and that no row carries a burn address on any of them.
-- Both survive the overlap; what would not survive is an arm carrying its own
-- exclusion, which is why they stay hoisted.
--
-- Two XRPL exclusions, not one:
--
--   * ACCOUNT_ZERO 'rrrrrrrrrrrrrrrrrrrrrhoLvTp' is the encoding of twenty zero
--     bytes -- the value an uninitialised AccountID serialises to, i.e. the one
--     a BUG produces. It is also what the protocol uses to mean "no account".
--   * ACCOUNT_ONE 'rrrrrrrrrrrrrrrrrrrrBZbvji' is the encoding of the AccountID
--     one, which the ledger uses as a placeholder issuer inside RippleState
--     entries. A payment addressed to it is unrecoverable.
--
-- Neither is refused by the length band -- 27 and 26 characters both sit inside
-- 25..35 -- so unlike Solana's all-zero pubkey these exclusions are the ONLY
-- thing keeping them out. That is exactly why they are listed rather than left
-- to the shape.
--
-- Discovery is from the catalogue and keyed on the marker migration 86 left --
-- the Solana incinerator literal -- so this loop finds precisely the nineteen
-- constraints 86 widened, no more and no fewer. The count assertion is what
-- turns "the loop found nothing", the failure mode of every catalogue-driven
-- migration, into a refusal instead of a success that changed nothing.
DO $migration102_addresses$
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
               LIKE '%1nc1nerator11111111111111111111111111111111%'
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
            RAISE EXCEPTION 'migration 102 cannot identify the address column of %.%',
                target.table_name, target.constraint_name
                USING ERRCODE = '23514';
        END IF;

        -- Three of these constraints carry a second, unrelated clause:
        -- `destination_address <> source_address`, the rule that stops a sweep
        -- paying a fee to move money to itself. It lives in the same expression
        -- as the shapes, which is precisely why a regex widening eats it.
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
            || ' OR %I ~ ''^r[1-9A-HJ-NP-Za-km-z]{24,34}$'''
            || ') AND %I <> ''0x0000000000000000000000000000000000000000'''
            || ' AND %I <> ''T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'''
            || ' AND %I <> ''11111111111111111111111111111111'''
            || ' AND %I <> ''1nc1nerator11111111111111111111111111111111'''
            || ' AND %I <> ''rrrrrrrrrrrrrrrrrrrrrhoLvTp'''
            || ' AND %I <> ''rrrrrrrrrrrrrrrrrrrrBZbvji'''
            || '%s)',
            target.table_name, target.constraint_name,
            address_column, address_column, address_column, address_column,
            address_column, address_column, address_column, address_column,
            address_column, address_column,
            extra_clause);
        widened := widened + 1;
    END LOOP;

    IF widened <> 19 THEN
        RAISE EXCEPTION
            'migration 102 expected 19 sweep address shapes to widen, found %', widened
            USING ERRCODE = '23514';
    END IF;
END;
$migration102_addresses$;

-- The twentieth. evm_account_nonce_states is the PARENT of
-- evm_sweep_nonce_allocations and upsertPreparationNonceState writes it FIRST on
-- the signing path, so an XRPL sweep that got past every check above would still
-- die on its very first insert -- inside the transaction that had already
-- resolved a signing key. That is exactly how the Tron lane failed
-- (internal/repositories/nonce_state_tron_shape_test.go is that regression) and
-- exactly what migration 86 had to fix by hand for Solana.
--
-- It is widened by name rather than by the loop because the loop's relname
-- filter is 'evm_sweep%' and this table's name is not.
ALTER TABLE public.evm_account_nonce_states
    DROP CONSTRAINT ck_evm_account_nonce_states_address,
    ADD CONSTRAINT ck_evm_account_nonce_states_address CHECK (
        (
            address ~ '^0x[0-9a-f]{40}$' OR
            address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' OR
            address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$' OR
            address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'
        ) AND address <> '0x0000000000000000000000000000000000000000'
          AND address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'
          AND address <> '11111111111111111111111111111111'
          AND address <> '1nc1nerator11111111111111111111111111111111'
          AND address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp'
          AND address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'
    );

-- ── 2. A flat drops fee ────────────────────────────────────────────────────
--
-- XRPL prices a transaction as a fee in drops that the sending account BURNS.
-- There is no gas limit and no price to multiply, so the shape is Tron's and
-- Solana's: the database stops asserting a decomposition it cannot verify and
-- keeps asserting the money invariant -- the cap is positive, and (via
-- ck_evm_sweep_native_plans_outcome, deliberately untouched) the plan's amount
-- accounts for it.
--
-- It is a NEW mode rather than a reuse of 'tron_resource' or 'solana_lamports'.
-- These rows are immutable evidence of how a fee was quoted, and calling an XRPL
-- drops cap a Tron resource cap would be a lie no later reader could unpick.
--
-- The anchor is a canonical BLOCK hash -- an XRPL ledger hash, 32 bytes like
-- every other chain's here -- so the 64-character form is correct.
ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_mode,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_mode CHECK (
        fee_mode IN ('none','legacy','eip1559','tron_resource','solana_lamports','xrpl_drops')
    );

-- The five existing arms are restated byte-for-byte from migration 86. A CHECK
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
            fee_mode = 'solana_lamports' AND fee_policy IN ('slow','normal','fast') AND
            fee_policy_digest ~ '^sha256:[0-9a-f]{64}$' AND
            fee_provider ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND
            fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
            fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000' AND
            fee_observed_base_fee_atomic = 0 AND
            gas_limit = 0 AND legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic = 0 AND max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic > 0
        ) OR (
            -- XRPL. Same flat shape as the two above; the difference is what the
            -- outcome CHECK does with it, and there it behaves like EVM rather
            -- than like Solana, because an XRPL account pays its own fee.
            fee_mode = 'xrpl_drops' AND fee_policy IN ('slow','normal','fast') AND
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

-- ── 3. The signed-intent protocol vocabulary ───────────────────────────────
--
-- This column speaks a DIFFERENT vocabulary from chain_runtime_identities:
-- migration 35 spells the EVM family 'evm' here and 'eip155' there. XRPL is
-- spelled the same in both -- see sweepIntentProfile in
-- internal/evmsweep/settlement.go, which exists only because of that mismatch.
ALTER TABLE public.evm_sweep_signed_transaction_intents
    DROP CONSTRAINT ck_evm_sweep_signed_intents_protocol,
    ADD CONSTRAINT ck_evm_sweep_signed_intents_protocol CHECK (
        protocol IN ('evm','tron','solana','xrpl')
    );

-- ── 4. The address lane mutex learns the family ────────────────────────────
--
-- THIS IS THE ONE THAT MATTERS. acquire_evm_address_lane_lock is what stops a
-- withdrawal and a sweep signing from the same address at once. Its ELSE arm
-- fails closed, so before this change every XRPL reservation aborted with 23514
-- 'address lane does not support namespace xrpl' -- which reads as a validation
-- bug, not as "this chain was never admitted". It is the first rejection reason
-- the Solana lane's first attempt collected, and it is unfixable in Go.
--
-- The three existing arms and the advisory-lock KEY are restated byte-for-byte
-- from migration 86. The key especially: an advisory lock is a mutex only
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
    ELSIF lane_namespace = 'xrpl' THEN
        -- base58check with Ripple's alphabet, which is a PERMUTATION of the same
        -- 58 characters, so the character class is identical to Tron's and
        -- Solana's. Compared exactly: two XRPL addresses differing only in case
        -- are two different accounts.
        --
        -- burn_address holds ACCOUNT_ZERO. Unlike Solana, the length band does
        -- NOT exclude it -- 27 characters sits inside 25..35 -- so this is the
        -- only thing keeping the null account off the lane. ACCOUNT_ONE is not
        -- named here for the reason burn_address holds exactly one value; it is
        -- excluded by the CHECK constraints above, which is where a lane
        -- identity has to survive being written down.
        address_pattern := '^r[1-9A-HJ-NP-Za-km-z]{24,34}$';
        burn_address := 'rrrrrrrrrrrrrrrrrrrrrhoLvTp';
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

-- ── 5. The account lane's CHAIN-CODE allowlist ─────────────────────────────
--
-- This is the guard a catalogue sweep for address shapes cannot find, and it is
-- the one that actually stops the signing path.
--
-- validate_evm_nonce_state_network (migration 35, widened for Solana by 96) is a
-- CHAIN-CODE allowlist naming 'ethereum', 'bsc', 'tron', 'solana' and their
-- suffixed forms. Its text contains no address, no burn constant and no
-- namespace, so section 1's catalogue loop cannot see it -- which is exactly how
-- migration 86 widened twenty constraints and left this one closed for Solana.
--
-- It refuses in the worst possible place. upsertPreparationNonceState is the
-- FIRST durable write on the signing path, so by the time it runs the worker has
-- claimed a lease, taken the advisory address-lane lock and resolved a signing
-- key. The refusal arrives after key material has been produced, rolls the whole
-- transaction back, and the next tick walks into the same wall: a lane that runs
-- its full schedule, consolidates nothing, and reports a constraint an operator
-- cannot map to any setting.
--
-- It stays an ALLOWLIST. Widened, not relaxed: the row IS the address lane on
-- every chain, and admitting an unknown chain code would register a lane for an
-- address whose shape nothing in this function has checked. Everything except
-- the added arms is restated from migration 96 unchanged, because a
-- CREATE OR REPLACE replaces the WHOLE body.
--
-- The XRPL arms mirror XRPLProfile.ChainCodePattern in
-- internal/evmsweep/protocol.go, which is the same literal the chain composes
-- its policy against. Chain codes are this deployment's own naming and never the
-- protocol's -- a CAIP-2 reference here is the ordinal 0, 1 or 2 -- so keeping
-- the two equal is what stops a network that provisions fine from being refused
-- at its first signature.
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
        chain_code IN ('ethereum', 'bsc', 'tron', 'solana', 'xrpl') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        chain_code ~ '^tron-[a-z0-9-]+$' OR
        chain_code ~ '^solana-[a-z0-9-]+$' OR
        chain_code ~ '^xrpl-[a-z0-9-]+$'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires a supported EVM, Tron, Solana or XRPL network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- ── 6. The signed intent's replay commitment ───────────────────────────────
--
-- Migration 86's version fails closed on any protocol it does not name.
-- Everything except the added arm is restated from it unchanged.
--
-- XRPL's replay protection is BOTH halves at once, which is why it needs both
-- pinned:
--
--   * Sequence is a strict per-account nonce, consumed on inclusion and refused
--     for anything else, so two transactions at one sequence are mutually
--     exclusive exactly as on EVM.
--   * LastLedgerSequence caps validity. Once a ledger at or above it is
--     validated, the transaction can never be included by anyone -- which is
--     what makes a non-inclusion PROVABLE rather than merely unobserved, and
--     therefore what can release a fee hold without a node round trip.
--
-- The allocated nonce must still be NULL. Migration 35's trigger assigns one
-- only to an address matching the EVM shape, so an r-address allocation is NULL
-- by construction -- and a non-NULL one reaching here would mean the allocation
-- and this signature disagree about what chain they are on, with the signature
-- carrying no nonce to honour the burned slot.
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
    ELSIF NEW.protocol = 'xrpl' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'an XRPL sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        -- BOTH, and neither alone is enough. The account sequence is what makes
        -- two signings mutually exclusive on chain; the last ledger sequence is
        -- what makes a non-inclusion provable. An intent missing the first could
        -- be included twice at different sequences; one missing the second could
        -- never release its fee hold.
        IF NEW.protocol_identity ->> 'account_sequence' IS NULL OR
           NEW.protocol_identity ->> 'last_ledger_sequence' IS NULL THEN
            RAISE EXCEPTION 'an XRPL sweep intent must pin its account sequence and last ledger sequence'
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
