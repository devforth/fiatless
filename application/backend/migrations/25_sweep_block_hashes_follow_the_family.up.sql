BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 25 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 25 — the sweep lane's block-hash CHECKs stop pinning the EVM spelling
-- on the tables the Tron lane writes.
--
-- Version 18 gave Tron's hashes their native spelling: the scanner stores a
-- Tron block hash as bare lowercase hex (pkg/chainhash), and every Tron row in
-- chain_blocks, chain_events and chain_transactions has been spelled that way
-- since. Version 20 followed the TRANSACTION hash down the sweep lane. Nobody
-- followed the BLOCK hash, and on a freshly purged database with the lane
-- switched on, the reserve task answered
--
--     task=canonical-tron-sweep-reserve
--       err="EVM native balance observation became stale"
--
-- on every cycle -- 188 in a row -- with task_health as the only witness. The
-- observation lane copied chain_blocks.block_hash into a go-ethereum
-- common.Hash and rendered it back through .Hex(), 0x-prefixed, so its
-- persist-side block lock (`lower(block_hash) = '0x...'`) matched no Tron row
-- and reported the claim stale; the same rendering sat in the two planners
-- and the execution prepare step. The Go side now carries the stored string
-- and compares it exactly. Behind it stood these four CHECKs, each pinning
-- `^0x[0-9a-f]{64}$` on a value the lane copies from chain_blocks:
--
--   evm_sweep_balance_observations.block_hash          native observation
--   evm_sweep_erc20_balance_observations.block_hash    TRC-20 observation
--   evm_sweep_native_plans.fee_observed_block_hash     the tron_resource arm
--   evm_sweep_erc20_plan_legs.fee_observed_block_hash  every arm
--
-- Found by following the lane in the test suite, not by grepping once: the
-- fixtures used to spell every family's block EVM-style, which is exactly how
-- the suite stayed green while the lane could not run. They spell Tron's the
-- way the scanner does now, and each relaxation below revealed the next guard.
--
-- FAMILY-CORRECT, NOT A BLIND UNION. Version 18 rejected `(0x)?` on a table
-- with no discriminator because it admits a Tron hash written EVM-style --
-- which is this very defect, one table earlier. Each table here does carry a
-- discriminator, so each arm names a family and constrains only it:
--
--   * the observation tables carry eip155_chain_id, NULL off EVM by the
--     chain-identity pairing, and a source_address whose Tron shape
--     (`^T[1-9A-HJ-NP-Za-km-z]{33}$`) no other family's address can take;
--     the EVM arm keeps the strict 0x rule, the Tron arm pins chainhash's own
--     bare pattern, and the rest (Solana, XRPL -- writers not yet converted,
--     format guaranteed by the chain_blocks row the FK names) is non-empty;
--   * the plan tables carry fee_mode, whose `tron_resource` value already
--     names the family; only that arm changes, and it becomes strict bare hex.
--
-- No NULL hole: every column an arm reads is NOT NULL except
-- eip155_chain_id, which is tested with IS NOT NULL, never compared.
ALTER TABLE evm_sweep_balance_observations
    DROP CONSTRAINT evm_sweep_balance_observations_block_hash_check;

ALTER TABLE evm_sweep_balance_observations
    ADD CONSTRAINT evm_sweep_balance_observations_block_hash_check
    CHECK (
        CASE
            WHEN eip155_chain_id IS NOT NULL THEN
                block_hash ~ '^0x[0-9a-f]{64}$'
                AND block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'
            WHEN source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' THEN
                block_hash ~ '^[0-9a-f]{64}$'
                AND block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'
            ELSE btrim(block_hash) <> ''
        END
    );

ALTER TABLE evm_sweep_erc20_balance_observations
    DROP CONSTRAINT evm_sweep_erc20_balance_observations_block_hash_check;

ALTER TABLE evm_sweep_erc20_balance_observations
    ADD CONSTRAINT evm_sweep_erc20_balance_observations_block_hash_check
    CHECK (
        CASE
            WHEN eip155_chain_id IS NOT NULL THEN
                block_hash ~ '^0x[0-9a-f]{64}$'
                AND block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'
            WHEN source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' THEN
                block_hash ~ '^[0-9a-f]{64}$'
                AND block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'
            ELSE btrim(block_hash) <> ''
        END
    );

-- The fee-shape CHECK is restated in full because a CHECK cannot be edited in
-- place; the only change is the tron_resource arm's two hash predicates.
ALTER TABLE evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_shape;

ALTER TABLE evm_sweep_native_plans
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_shape
    CHECK (((((fee_mode)::text = 'none'::text) AND ((fee_policy)::text = 'none'::text) AND ((fee_provider)::text = ''::text) AND (fee_policy_digest = ''::text) AND (fee_observed_block_position = 0) AND (fee_observed_block_hash = ''::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (0)::numeric)) OR (((fee_mode)::text = 'legacy'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = ((gas_limit)::numeric * legacy_gas_price_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = ((gas_limit)::numeric * max_fee_per_gas_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'xrpl_drops'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric))));

ALTER TABLE evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor;

ALTER TABLE evm_sweep_erc20_plan_legs
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor
    CHECK (
        CASE fee_mode
            WHEN 'tron_resource' THEN
                fee_observed_block_hash ~ '^[0-9a-f]{64}$'
                AND fee_observed_block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'
            ELSE
                fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'
                AND fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'
        END
    );

-- Each ALTER above validates every existing row. The proof asks the catalog
-- rather than writing rows (every column is NOT NULL and a probe row would
-- need a valid item, block, checkpoint and policy): the four constraints are
-- installed under their names, the Tron arms are strict bare hex, and the EVM
-- arms kept their 0x rule.
DO $proof$
DECLARE
    definition TEXT;
    evm_arms INT;
BEGIN
    FOR definition IN
        SELECT pg_get_constraintdef(oid) FROM pg_constraint
         WHERE contype = 'c' AND conname IN (
            'evm_sweep_balance_observations_block_hash_check',
            'evm_sweep_erc20_balance_observations_block_hash_check')
    LOOP
        IF definition NOT LIKE '%eip155_chain_id IS NOT NULL%'
           OR definition NOT LIKE '%^0x[0-9a-f]{64}$%'
           OR definition NOT LIKE '%^T[1-9A-HJ-NP-Za-km-z]{33}$%'
           OR definition NOT LIKE '%^[0-9a-f]{64}$%'
           OR definition NOT LIKE '%btrim(block_hash)%' THEN
            RAISE EXCEPTION 'an observation block_hash CHECK lost one of its three arms: %', definition
                USING ERRCODE = '23514';
        END IF;
    END LOOP;
    IF (SELECT count(*) FROM pg_constraint WHERE contype = 'c' AND conname IN (
            'evm_sweep_balance_observations_block_hash_check',
            'evm_sweep_erc20_balance_observations_block_hash_check')) <> 2 THEN
        RAISE EXCEPTION 'migration 25 did not install both observation CHECKs' USING ERRCODE = '23514';
    END IF;

    SELECT pg_get_constraintdef(oid) INTO definition FROM pg_constraint
     WHERE contype = 'c' AND conname = 'ck_evm_sweep_native_plans_fee_shape';
    -- legacy, eip1559, solana_lamports and xrpl_drops keep the EVM rule; only
    -- tron_resource carries the bare one.
    evm_arms := (length(definition) - length(replace(definition, '^0x[0-9a-f]{64}$', '')))
                / length('^0x[0-9a-f]{64}$');
    IF definition IS NULL OR evm_arms <> 4
       OR (length(definition) - length(replace(definition, '''^[0-9a-f]{64}$''', '')))
          / length('''^[0-9a-f]{64}$''') <> 1 THEN
        RAISE EXCEPTION 'the native plan fee-shape CHECK does not carry exactly one bare arm beside four EVM arms (evm arms = %)', evm_arms
            USING ERRCODE = '23514';
    END IF;

    SELECT pg_get_constraintdef(oid) INTO definition FROM pg_constraint
     WHERE contype = 'c' AND conname = 'ck_evm_sweep_erc20_plan_legs_fee_anchor';
    IF definition IS NULL OR definition NOT LIKE '%tron_resource%'
       OR definition NOT LIKE '%^[0-9a-f]{64}$%'
       OR definition NOT LIKE '%^0x[0-9a-f]{64}$%' THEN
        RAISE EXCEPTION 'the ERC-20 plan leg fee anchor is not family-correct: %', definition
            USING ERRCODE = '23514';
    END IF;
END;
$proof$;

COMMIT;
