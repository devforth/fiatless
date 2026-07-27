BEGIN;

-- Migration 20 — immutable native threshold and single-leg planning evidence.
--
-- Threshold interpretation and lifecycle decisions remain in fenced Go
-- transactions. This table only preserves the exact inputs/result selected by
-- the first writer. It contains no hold, nonce, key, signed bytes, or send
-- state.

ALTER TABLE evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_id_network_asset
        UNIQUE (id, blockchain_id, chain_asset_id);

ALTER TABLE evm_sweep_balance_observations
    ADD CONSTRAINT uq_evm_sweep_balance_observations_id_item_network
        UNIQUE (id, evm_sweep_item_id, blockchain_id);

CREATE TABLE evm_sweep_native_plans (
    id                              UUID PRIMARY KEY,
    evm_sweep_item_id               UUID NOT NULL,
    balance_observation_id          UUID NOT NULL,
    blockchain_id                   UUID NOT NULL,
    chain_asset_id                  UUID NOT NULL,
    outcome                         VARCHAR(32) NOT NULL
                                        CHECK (outcome IN ('zero_balance','below_threshold','native_transfer')),
    source_address                  TEXT NOT NULL CHECK (
                                        source_address ~ '^0x[0-9a-f]{40}$' AND
                                        source_address <> '0x0000000000000000000000000000000000000000'),
    destination_address             TEXT NOT NULL CHECK (
                                        destination_address ~ '^0x[0-9a-f]{40}$' AND
                                        destination_address <> '0x0000000000000000000000000000000000000000'),
    eip155_chain_id                 BIGINT NOT NULL CHECK (eip155_chain_id > 0),
    sweep_policy_digest             TEXT NOT NULL CHECK (btrim(sweep_policy_digest) <> ''),
    balance_ceiling_atomic          NUMERIC NOT NULL,
    minimum_sweep_amount_atomic     NUMERIC NOT NULL,
    retain_amount_atomic            NUMERIC NOT NULL,
    fee_policy                      VARCHAR(16) NOT NULL
                                        CHECK (fee_policy IN ('none','slow','normal','fast')),
    fee_mode                        VARCHAR(16) NOT NULL
                                        CHECK (fee_mode IN ('none','legacy','eip1559')),
    fee_policy_digest               TEXT NOT NULL,
    fee_provider                    VARCHAR(100) NOT NULL,
    fee_observed_block_position     BIGINT NOT NULL CHECK (fee_observed_block_position >= 0),
    fee_observed_block_hash         TEXT NOT NULL,
    fee_observed_base_fee_atomic    NUMERIC NOT NULL,
    gas_limit                       BIGINT NOT NULL CHECK (gas_limit >= 0),
    legacy_gas_price_atomic         NUMERIC NOT NULL,
    max_priority_fee_atomic         NUMERIC NOT NULL,
    max_fee_per_gas_atomic          NUMERIC NOT NULL,
    maximum_fee_atomic              NUMERIC NOT NULL,
    amount_atomic                   NUMERIC NOT NULL,
    planned_at                      TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_evm_sweep_native_plans_item
        FOREIGN KEY (evm_sweep_item_id, blockchain_id, chain_asset_id)
        REFERENCES evm_sweep_items(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_native_plans_observation
        FOREIGN KEY (balance_observation_id, evm_sweep_item_id, blockchain_id)
        REFERENCES evm_sweep_balance_observations(id, evm_sweep_item_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT uq_evm_sweep_native_plans_item UNIQUE (evm_sweep_item_id),
    CONSTRAINT ck_evm_sweep_native_plans_addresses
        CHECK (source_address <> destination_address),
    CONSTRAINT ck_evm_sweep_native_plans_balance_ceiling CHECK (
        balance_ceiling_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        balance_ceiling_atomic >= 0 AND balance_ceiling_atomic = trunc(balance_ceiling_atomic) AND
        balance_ceiling_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_minimum CHECK (
        minimum_sweep_amount_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        minimum_sweep_amount_atomic > 0 AND
        minimum_sweep_amount_atomic = trunc(minimum_sweep_amount_atomic) AND
        minimum_sweep_amount_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_retain CHECK (
        retain_amount_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        retain_amount_atomic >= 0 AND retain_amount_atomic = trunc(retain_amount_atomic) AND
        retain_amount_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_observed_base_fee CHECK (
        fee_observed_base_fee_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        fee_observed_base_fee_atomic >= 0 AND
        fee_observed_base_fee_atomic = trunc(fee_observed_base_fee_atomic) AND
        fee_observed_base_fee_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_legacy_price CHECK (
        legacy_gas_price_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        legacy_gas_price_atomic >= 0 AND legacy_gas_price_atomic = trunc(legacy_gas_price_atomic) AND
        legacy_gas_price_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_priority_fee CHECK (
        max_priority_fee_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        max_priority_fee_atomic >= 0 AND max_priority_fee_atomic = trunc(max_priority_fee_atomic) AND
        max_priority_fee_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_max_fee_per_gas CHECK (
        max_fee_per_gas_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        max_fee_per_gas_atomic >= 0 AND max_fee_per_gas_atomic = trunc(max_fee_per_gas_atomic) AND
        max_fee_per_gas_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_maximum_fee CHECK (
        maximum_fee_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        maximum_fee_atomic >= 0 AND maximum_fee_atomic = trunc(maximum_fee_atomic) AND
        maximum_fee_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_amount CHECK (
        amount_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        amount_atomic >= 0 AND amount_atomic = trunc(amount_atomic) AND
        amount_atomic <= 115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_native_plans_fee_shape CHECK (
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
        )
    ),
    CONSTRAINT ck_evm_sweep_native_plans_outcome CHECK (
        (outcome = 'zero_balance' AND balance_ceiling_atomic = 0 AND
         fee_mode = 'none' AND amount_atomic = 0) OR
        (outcome = 'below_threshold' AND balance_ceiling_atomic > 0 AND amount_atomic = 0) OR
        (outcome = 'native_transfer' AND balance_ceiling_atomic > 0 AND
         fee_mode <> 'none' AND amount_atomic > 0 AND
         balance_ceiling_atomic = retain_amount_atomic + maximum_fee_atomic + amount_atomic)
    )
);

CREATE INDEX idx_evm_sweep_native_plans_observation
    ON evm_sweep_native_plans (balance_observation_id, planned_at DESC);

CREATE FUNCTION reject_evm_sweep_native_plan_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep native plans are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER evm_sweep_native_plans_immutable
BEFORE UPDATE OR DELETE ON evm_sweep_native_plans
FOR EACH ROW EXECUTE FUNCTION reject_evm_sweep_native_plan_mutation();

COMMIT;
