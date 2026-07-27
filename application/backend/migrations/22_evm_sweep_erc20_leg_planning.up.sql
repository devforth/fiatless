BEGIN;

-- Migration 22 — immutable ERC-20 threshold and dependent-leg planning
-- evidence. Threshold interpretation, fee quoting, dependency construction,
-- and replay decisions stay in fenced Go transactions. These tables contain
-- no hold, nonce, key, signed payload, task, or broadcast authority.

CREATE TABLE evm_sweep_erc20_plans (
    id                              UUID PRIMARY KEY,
    evm_sweep_item_id               UUID NOT NULL,
    erc20_balance_observation_id    UUID NOT NULL,
    blockchain_id                   UUID NOT NULL,
    token_chain_asset_id            UUID NOT NULL,
    native_chain_asset_id           UUID NOT NULL,
    token_contract_address          TEXT NOT NULL CHECK (
                                        token_contract_address ~ '^0x[0-9a-f]{40}$' AND
                                        token_contract_address <> '0x0000000000000000000000000000000000000000'),
    source_address                  TEXT NOT NULL CHECK (
                                        source_address ~ '^0x[0-9a-f]{40}$' AND
                                        source_address <> '0x0000000000000000000000000000000000000000'),
    treasury_address                TEXT NOT NULL CHECK (
                                        treasury_address ~ '^0x[0-9a-f]{40}$' AND
                                        treasury_address <> '0x0000000000000000000000000000000000000000'),
    eip155_chain_id                 BIGINT NOT NULL CHECK (eip155_chain_id > 0),
    sweep_policy_digest             TEXT NOT NULL CHECK (btrim(sweep_policy_digest) <> ''),
    token_balance_ceiling_atomic    NUMERIC NOT NULL,
    native_balance_ceiling_atomic   NUMERIC NOT NULL,
    minimum_sweep_amount_atomic     NUMERIC NOT NULL,
    retain_amount_atomic            NUMERIC NOT NULL,
    token_amount_atomic             NUMERIC NOT NULL,
    fee_policy                      VARCHAR(16) NOT NULL
                                        CHECK (fee_policy IN ('none','slow','normal','fast')),
    fee_policy_digest               TEXT NOT NULL,
    outcome                         VARCHAR(32) NOT NULL
                                        CHECK (outcome IN ('zero_balance','below_threshold','token_transfer')),
    aggregate_maximum_fee_atomic    NUMERIC NOT NULL,
    planned_at                      TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_evm_sweep_erc20_plans_item
        FOREIGN KEY (evm_sweep_item_id, blockchain_id, token_chain_asset_id)
        REFERENCES evm_sweep_items(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_erc20_plans_observation
        FOREIGN KEY (erc20_balance_observation_id, evm_sweep_item_id, blockchain_id)
        REFERENCES evm_sweep_erc20_balance_observations(id, evm_sweep_item_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_erc20_plans_token_asset
        FOREIGN KEY (token_chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_erc20_plans_native_asset
        FOREIGN KEY (native_chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT uq_evm_sweep_erc20_plans_identity UNIQUE (id, blockchain_id),
    CONSTRAINT uq_evm_sweep_erc20_plans_item UNIQUE (evm_sweep_item_id),
    CONSTRAINT ck_evm_sweep_erc20_plans_assets
        CHECK (token_chain_asset_id <> native_chain_asset_id),
    CONSTRAINT ck_evm_sweep_erc20_plans_addresses
        CHECK (source_address <> treasury_address),
    CONSTRAINT ck_evm_sweep_erc20_plans_token_ceiling CHECK (
        token_balance_ceiling_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        token_balance_ceiling_atomic >= 0 AND
        token_balance_ceiling_atomic = trunc(token_balance_ceiling_atomic) AND
        token_balance_ceiling_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plans_native_ceiling CHECK (
        native_balance_ceiling_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        native_balance_ceiling_atomic >= 0 AND
        native_balance_ceiling_atomic = trunc(native_balance_ceiling_atomic) AND
        native_balance_ceiling_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plans_minimum CHECK (
        minimum_sweep_amount_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        minimum_sweep_amount_atomic > 0 AND
        minimum_sweep_amount_atomic = trunc(minimum_sweep_amount_atomic) AND
        minimum_sweep_amount_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plans_retain CHECK (
        retain_amount_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        retain_amount_atomic >= 0 AND
        retain_amount_atomic = trunc(retain_amount_atomic) AND
        retain_amount_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plans_token_amount CHECK (
        token_amount_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        token_amount_atomic >= 0 AND
        token_amount_atomic = trunc(token_amount_atomic) AND
        token_amount_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plans_aggregate_fee CHECK (
        aggregate_maximum_fee_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        aggregate_maximum_fee_atomic >= 0 AND
        aggregate_maximum_fee_atomic = trunc(aggregate_maximum_fee_atomic) AND
        aggregate_maximum_fee_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plans_outcome CHECK (
        (
            outcome = 'zero_balance' AND token_balance_ceiling_atomic = 0 AND
            token_amount_atomic = 0 AND fee_policy = 'none' AND
            fee_policy_digest = '' AND aggregate_maximum_fee_atomic = 0
        ) OR (
            outcome = 'below_threshold' AND token_balance_ceiling_atomic > 0 AND
            token_amount_atomic = 0 AND fee_policy = 'none' AND
            fee_policy_digest = '' AND aggregate_maximum_fee_atomic = 0
        ) OR (
            outcome = 'token_transfer' AND token_balance_ceiling_atomic > 0 AND
            token_amount_atomic > 0 AND
            token_balance_ceiling_atomic = retain_amount_atomic + token_amount_atomic AND
            fee_policy IN ('slow','normal','fast') AND
            fee_policy_digest ~ '^sha256:[0-9a-f]{64}$' AND
            aggregate_maximum_fee_atomic > 0
        )
    )
);

CREATE INDEX idx_evm_sweep_erc20_plans_observation
    ON evm_sweep_erc20_plans (erc20_balance_observation_id, planned_at DESC);

CREATE TABLE evm_sweep_erc20_plan_legs (
    id                              UUID PRIMARY KEY,
    erc20_plan_id                   UUID NOT NULL,
    blockchain_id                   UUID NOT NULL,
    ordinal                         SMALLINT NOT NULL CHECK (ordinal BETWEEN 0 AND 1),
    kind                            VARCHAR(32) NOT NULL
                                        CHECK (kind IN ('gas_top_up','token_transfer')),
    depends_on_leg_id               UUID,
    from_address                    TEXT NOT NULL CHECK (
                                        from_address ~ '^0x[0-9a-f]{40}$' AND
                                        from_address <> '0x0000000000000000000000000000000000000000'),
    to_address                      TEXT NOT NULL CHECK (
                                        to_address ~ '^0x[0-9a-f]{40}$' AND
                                        to_address <> '0x0000000000000000000000000000000000000000'),
    value_atomic                    NUMERIC NOT NULL,
    calldata                        BYTEA NOT NULL,
    calldata_digest                 TEXT NOT NULL CHECK (
                                        calldata_digest ~ '^sha256:[0-9a-f]{64}$'),
    fee_observed_block_position     BIGINT NOT NULL CHECK (fee_observed_block_position >= 0),
    fee_observed_block_hash         TEXT NOT NULL CHECK (
                                        fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
                                        fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'),
    fee_observed_base_fee_atomic    NUMERIC NOT NULL,
    fee_provider                    VARCHAR(100) NOT NULL CHECK (
                                        fee_provider ~ '^[a-z0-9][a-z0-9._-]{0,99}$'),
    fee_mode                        VARCHAR(16) NOT NULL CHECK (fee_mode IN ('legacy','eip1559')),
    gas_limit                       BIGINT NOT NULL CHECK (gas_limit > 0),
    legacy_gas_price_atomic         NUMERIC NOT NULL,
    max_priority_fee_atomic         NUMERIC NOT NULL,
    max_fee_per_gas_atomic          NUMERIC NOT NULL,
    maximum_fee_atomic              NUMERIC NOT NULL,
    CONSTRAINT fk_evm_sweep_erc20_plan_legs_plan
        FOREIGN KEY (erc20_plan_id, blockchain_id)
        REFERENCES evm_sweep_erc20_plans(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT uq_evm_sweep_erc20_plan_legs_identity UNIQUE (id, erc20_plan_id),
    CONSTRAINT fk_evm_sweep_erc20_plan_legs_dependency
        FOREIGN KEY (depends_on_leg_id, erc20_plan_id)
        REFERENCES evm_sweep_erc20_plan_legs(id, erc20_plan_id)
        ON DELETE RESTRICT DEFERRABLE INITIALLY IMMEDIATE,
    CONSTRAINT uq_evm_sweep_erc20_plan_legs_ordinal UNIQUE (erc20_plan_id, ordinal),
    CONSTRAINT uq_evm_sweep_erc20_plan_legs_kind UNIQUE (erc20_plan_id, kind),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_addresses CHECK (from_address <> to_address),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_dependency CHECK (
        depends_on_leg_id IS NULL OR depends_on_leg_id <> id),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_value CHECK (
        value_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        value_atomic >= 0 AND value_atomic = trunc(value_atomic) AND
        value_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_observed_base_fee CHECK (
        fee_observed_base_fee_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        fee_observed_base_fee_atomic >= 0 AND
        fee_observed_base_fee_atomic = trunc(fee_observed_base_fee_atomic) AND
        fee_observed_base_fee_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_legacy_price CHECK (
        legacy_gas_price_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        legacy_gas_price_atomic >= 0 AND
        legacy_gas_price_atomic = trunc(legacy_gas_price_atomic) AND
        legacy_gas_price_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_priority_fee CHECK (
        max_priority_fee_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        max_priority_fee_atomic >= 0 AND
        max_priority_fee_atomic = trunc(max_priority_fee_atomic) AND
        max_priority_fee_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_max_fee_per_gas CHECK (
        max_fee_per_gas_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        max_fee_per_gas_atomic >= 0 AND
        max_fee_per_gas_atomic = trunc(max_fee_per_gas_atomic) AND
        max_fee_per_gas_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_maximum_fee CHECK (
        maximum_fee_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
        maximum_fee_atomic > 0 AND maximum_fee_atomic = trunc(maximum_fee_atomic) AND
        maximum_fee_atomic <=
            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_kind_shape CHECK (
        (
            kind = 'gas_top_up' AND ordinal = 0 AND depends_on_leg_id IS NULL AND
            value_atomic > 0 AND octet_length(calldata) = 0
        ) OR (
            kind = 'token_transfer' AND value_atomic = 0 AND
            octet_length(calldata) = 68 AND
            ((ordinal = 0 AND depends_on_leg_id IS NULL) OR
             (ordinal = 1 AND depends_on_leg_id IS NOT NULL))
        )
    ),
    CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape CHECK (
        (
            fee_mode = 'legacy' AND fee_observed_base_fee_atomic = 0 AND
            legacy_gas_price_atomic > 0 AND max_priority_fee_atomic = 0 AND
            max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic = gas_limit * legacy_gas_price_atomic
        ) OR (
            fee_mode = 'eip1559' AND legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic > 0 AND
            max_fee_per_gas_atomic >= max_priority_fee_atomic AND
            maximum_fee_atomic = gas_limit * max_fee_per_gas_atomic
        )
    )
);

CREATE FUNCTION reject_evm_sweep_erc20_plan_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep ERC-20 plans are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE FUNCTION reject_evm_sweep_erc20_plan_leg_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep ERC-20 plan legs are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER evm_sweep_erc20_plans_immutable
BEFORE UPDATE OR DELETE ON evm_sweep_erc20_plans
FOR EACH ROW EXECUTE FUNCTION reject_evm_sweep_erc20_plan_mutation();

CREATE TRIGGER evm_sweep_erc20_plan_legs_immutable
BEFORE UPDATE OR DELETE ON evm_sweep_erc20_plan_legs
FOR EACH ROW EXECUTE FUNCTION reject_evm_sweep_erc20_plan_leg_mutation();

COMMIT;
