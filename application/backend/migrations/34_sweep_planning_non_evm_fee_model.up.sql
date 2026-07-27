BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 34 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 34 — sweep planning accepts a non-EVM fee model.
--
-- The sweep lane is built and proven for EVM but the PLANNING tables hardcode
-- three EVM assumptions, each of which refuses a Tron row outright:
--
--   1. The fee is gas * price. `ck_evm_sweep_native_plans_fee_shape` asserts
--      `maximum_fee_atomic = gas_limit * <price>`. Tron prices bandwidth and
--      energy as one worst-case SUN cap with no gas limit at all.
--   2. An address is 0x + 40 lowercase hex. Tron addresses are base58check.
--   3. Every plan has an EIP-155 chain id. Tron's runtime reference is not an
--      integer.
--
-- WHAT THIS MIGRATION DELIBERATELY DOES NOT DO.
--
-- It does not restructure the item -> execution relationship. That change ("one
-- plan, many items") is needed only by Bitcoin, whose withdrawal already spends
-- every deposit UTXO in a single transaction — so BTC sweeping is a fee
-- optimisation, not a requirement — and Bitcoin has no canonical decoder, so it
-- cannot settle a sweep at all yet. Tron, the only chain that can sweep in the
-- near term, is protocol-incapable of batching: Tron.proto carries the comment
-- "only support size = 1" on a transaction's contract list. One item, one
-- transaction, N ordered legs is exactly what the schema already encodes, and
-- migration 33 already proved the N-legs-one-hold fan-out that TRC-20 needs.
--
-- It also adds no COLUMNS. The fee model is discriminated by the `fee_mode`
-- column that already exists, because migration 24 grants INSERT per-column:
-- a new column would silently be missing from five explicit grant lists and
-- every insert would fail with 42501, blamed on the wrong thing.
--
-- The one constraint deliberately left untouched is
-- `ck_evm_sweep_native_plans_outcome`. Its transfer arm reads `fee_mode <> 'none'`
-- and asserts the conservation identity
-- `balance_ceiling = retain + maximum_fee + amount`. A new fee mode satisfies it
-- unchanged, so conservation keeps binding on every chain. That is the single
-- most important line in these tables and the correct action on it is nothing.

-- ── 1. Fee-mode discriminator ──────────────────────────────────────────────
--
-- Both fee_mode restrictions are UNNAMED inline column CHECKs, so their
-- generated names are resolved from the catalogue rather than guessed. Failing
-- to find one is fatal: silently skipping it would leave the enum closed and
-- every Tron insert would be refused by a constraint this migration believed it
-- had already widened.
DO $$
DECLARE
    target RECORD;
    located TEXT;
BEGIN
    FOR target IN
        SELECT *
          FROM (VALUES
              ('evm_sweep_native_plans',
               'fee_mode IN (''none'',''legacy'',''eip1559'',''tron_resource'')'),
              ('evm_sweep_erc20_plan_legs',
               'fee_mode IN (''legacy'',''eip1559'',''tron_resource'')')
          ) AS t(table_name, widened)
    LOOP
        SELECT constraint_row.conname
          INTO located
          FROM pg_constraint AS constraint_row
          JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
         WHERE relation.relname = target.table_name
           AND constraint_row.contype = 'c'
           AND pg_get_constraintdef(constraint_row.oid) LIKE '%fee_mode%'
           -- The enum restriction, not the fee-shape or fee-quote constraints
           -- that also mention the column.
           AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%gas_limit%'
           AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%fee_quote_started_at%'
           AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%outcome%';
        IF located IS NULL THEN
            RAISE EXCEPTION 'no fee_mode enum constraint located on %', target.table_name
                USING ERRCODE = '23514';
        END IF;
        EXECUTE format(
            'ALTER TABLE public.%I DROP CONSTRAINT %I', target.table_name, located);
        EXECUTE format(
            'ALTER TABLE public.%I ADD CONSTRAINT %I CHECK (%s)',
            target.table_name,
            'ck_' || target.table_name || '_fee_mode',
            target.widened);
    END LOOP;
END;
$$;

-- ── 2. Native plan fee shape ───────────────────────────────────────────────
--
-- PostgreSQL has no ALTER CONSTRAINT for a CHECK, so the whole body is
-- restated. The none/legacy/eip1559 arms are byte-for-byte identical to
-- migration 20; only the final arm is new. Every fee column stays NOT NULL and
-- "not applicable" is 0 — never NULL. A NULL in any of them would make the
-- conservation identity in ck_..._outcome evaluate to NULL, and PostgreSQL
-- treats a NULL CHECK as SATISFIED: a plan whose amount does not account for
-- its own fee would be accepted, permanently, into an immutable table.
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
            -- Tron: one worst-case resource cap. There is no gas limit and no
            -- price to multiply, so the database stops asserting a
            -- decomposition it cannot verify and keeps asserting the things
            -- that are money invariants: the cap is positive, and (via
            -- ck_..._outcome) the plan's amount accounts for it.
            --
            -- The fee anchor is a canonical block hash in THIS DEPLOYMENT'S
            -- storage form, which is 0x-prefixed on every chain. Tron's own RPC
            -- returns a bare block id, but internal/chainsync/tron/rpc_source.go
            -- prefixes it before it ever reaches chain_blocks -- so a bare regex
            -- here would demand a spelling the ledger never stores, and the
            -- anchor could not be joined back to its block.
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

-- Migration 23 independently re-enumerates the EVM fee modes. Widening only
-- migration 20's constraints would still refuse every Tron plan — and the error
-- would name the fee-quote TIMESTAMP, sending the reader to the wrong place.
-- The negative predicate is used deliberately so the two lists cannot drift
-- apart again the next time a fee mode is added.
ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_quote_started_at,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_quote_started_at CHECK (
        (fee_mode = 'none' AND fee_quote_started_at IS NULL) OR
        (fee_mode <> 'none' AND
         fee_quote_started_at IS NOT NULL AND fee_quote_started_at <= planned_at)
    );

-- ── 3. ERC-20 leg fee shape ────────────────────────────────────────────────
--
-- The multi-leg table repeats the whole problem. TRC-20 needs exactly the same
-- two-leg shape migration 33 built: a resource top-up funding a contract call.
-- `gas_limit > 0` moves from the column into the EVM arms, where it already
-- appears, so the column CHECK can accept 0 for a chain with no gas.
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

-- The leg's gas_limit and fee anchor, relaxed by the same reasoning. Both are
-- re-tightened inside the arms above for the EVM modes.
DO $$
DECLARE
    located TEXT;
BEGIN
    SELECT constraint_row.conname INTO located
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
     WHERE relation.relname = 'evm_sweep_erc20_plan_legs'
       AND constraint_row.contype = 'c'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%gas_limit > 0%'
       AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%fee_mode%';
    IF located IS NULL THEN
        RAISE EXCEPTION 'no gas_limit column CHECK located on evm_sweep_erc20_plan_legs'
            USING ERRCODE = '23514';
    END IF;
    EXECUTE format(
        'ALTER TABLE public.evm_sweep_erc20_plan_legs DROP CONSTRAINT %I', located);
END;
$$;

ALTER TABLE public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_gas_limit CHECK (gas_limit >= 0);

DO $$
DECLARE
    located TEXT;
BEGIN
    SELECT constraint_row.conname INTO located
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
     WHERE relation.relname = 'evm_sweep_erc20_plan_legs'
       AND constraint_row.contype = 'c'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%fee_observed_block_hash ~%'
       AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%fee_mode%';
    IF located IS NULL THEN
        RAISE EXCEPTION 'no fee_observed_block_hash CHECK located on evm_sweep_erc20_plan_legs'
            USING ERRCODE = '23514';
    END IF;
    EXECUTE format(
        'ALTER TABLE public.evm_sweep_erc20_plan_legs DROP CONSTRAINT %I', located);
END;
$$;

ALTER TABLE public.evm_sweep_erc20_plan_legs
    -- One shape, not a union: canonical block hashes are 0x-prefixed on every
    -- chain in this deployment, so the EVM shape already accepts Tron's.
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor CHECK (
        fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
        fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'
    );

-- ── 4. Addresses become a shape union ──────────────────────────────────────
--
-- A CHECK cannot subquery, so the constraint cannot look up the chain's
-- namespace; it asserts a union of accepted SHAPES instead. That is sufficient
-- because identity is pinned elsewhere and more strongly: composite foreign
-- keys tie a plan's addresses to its item and session, migration 28's link
-- trigger compares them for equality, and the address-lane advisory lock
-- asserts canonicality per namespace.
--
-- The burn-address exclusions are carried across deliberately. They live in the
-- same CHECK expression as the format assertion, so a careless "relax the
-- regex" edit deletes them too. Tron's burn address is a base58 string, not a
-- run of zeroes.
DO $$
DECLARE
    target RECORD;
    located TEXT;
BEGIN
    FOR target IN
        SELECT *
          FROM (VALUES
              ('evm_sweep_sessions', 'treasury_address'),
              ('evm_sweep_items', 'source_address'),
              ('evm_sweep_balance_observations', 'source_address'),
              ('evm_sweep_native_plans', 'source_address'),
              ('evm_sweep_native_plans', 'destination_address'),
              ('evm_sweep_erc20_balance_observations', 'source_address'),
              ('evm_sweep_erc20_balance_observations', 'token_contract_address'),
              ('evm_sweep_erc20_plans', 'source_address'),
              ('evm_sweep_erc20_plans', 'treasury_address'),
              ('evm_sweep_erc20_plans', 'token_contract_address'),
              ('evm_sweep_erc20_plan_legs', 'from_address'),
              ('evm_sweep_erc20_plan_legs', 'to_address')
          ) AS t(table_name, column_name)
    LOOP
        SELECT constraint_row.conname INTO located
          FROM pg_constraint AS constraint_row
          JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
         WHERE relation.relname = target.table_name
           AND constraint_row.contype = 'c'
           AND pg_get_constraintdef(constraint_row.oid)
               LIKE '%' || target.column_name || ' ~%'
           AND pg_get_constraintdef(constraint_row.oid) LIKE '%[0-9a-f]{40}%';
        IF located IS NULL THEN
            RAISE EXCEPTION 'no hex address CHECK located on %.%',
                target.table_name, target.column_name
                USING ERRCODE = '23514';
        END IF;
        EXECUTE format(
            'ALTER TABLE public.%I DROP CONSTRAINT %I', target.table_name, located);
        EXECUTE format($shape$
            ALTER TABLE public.%I ADD CONSTRAINT %I CHECK (
                (
                    %I ~ '^0x[0-9a-f]{40}$' AND
                    %I <> '0x0000000000000000000000000000000000000000'
                ) OR (
                    %I ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' AND
                    %I <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'
                )
            )$shape$,
            target.table_name,
            'ck_' || target.table_name || '_' || target.column_name || '_shape',
            target.column_name, target.column_name,
            target.column_name, target.column_name);
    END LOOP;
END;
$$;

-- ── 5. eip155_chain_id becomes per-namespace ───────────────────────────────
--
-- The column stays: dropping it would rewrite four explicit grant lists and ten
-- Go queries for no near-term gain. It becomes nullable instead — but
-- `CHECK (eip155_chain_id > 0)` is SATISFIED by NULL, so relaxing NOT NULL
-- alone would silently let an EVM plan lose the cross-chain replay fence the
-- signing boundary hands to the signer. One constraint trigger restores
-- fail-closed on both sides: an EVM row must carry it, a non-EVM row must not.
ALTER TABLE public.evm_sweep_balance_observations
    ALTER COLUMN eip155_chain_id DROP NOT NULL;
ALTER TABLE public.evm_sweep_native_plans
    ALTER COLUMN eip155_chain_id DROP NOT NULL;
ALTER TABLE public.evm_sweep_erc20_balance_observations
    ALTER COLUMN eip155_chain_id DROP NOT NULL;
ALTER TABLE public.evm_sweep_erc20_plans
    ALTER COLUMN eip155_chain_id DROP NOT NULL;

CREATE FUNCTION public.assert_sweep_chain_identity_pairing()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    chain_namespace TEXT;
BEGIN
    SELECT runtime.namespace INTO chain_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'sweep row references a network with no runtime identity'
            USING ERRCODE = '23503';
    END IF;
    IF chain_namespace = 'eip155' THEN
        IF NEW.eip155_chain_id IS NULL THEN
            RAISE EXCEPTION 'an eip155 sweep row must carry its EIP-155 chain id'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.eip155_chain_id IS NOT NULL THEN
        RAISE EXCEPTION 'a % sweep row must not carry an EIP-155 chain id', chain_namespace
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_balance_observations_chain_identity
BEFORE INSERT ON public.evm_sweep_balance_observations
FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

CREATE TRIGGER evm_sweep_native_plans_chain_identity
BEFORE INSERT ON public.evm_sweep_native_plans
FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

CREATE TRIGGER evm_sweep_erc20_balance_observations_chain_identity
BEFORE INSERT ON public.evm_sweep_erc20_balance_observations
FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

CREATE TRIGGER evm_sweep_erc20_plans_chain_identity
BEFORE INSERT ON public.evm_sweep_erc20_plans
FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

COMMIT;
