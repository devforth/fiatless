BEGIN;

-- Migration 23 — immutable sweep-plan generations and fee-quote start time.
--
-- Expiry and current-plan selection remain fenced Go workflow. The schema
-- only preserves a total per-item generation order, one plan per immutable
-- balance observation, and the database time at which a non-historical fee
-- quote began. Existing exact-block observation identity is intentionally
-- unchanged: replaying the same block cannot launder wall-clock freshness.

ALTER TABLE evm_sweep_native_plans
    ADD COLUMN plan_generation BIGINT NOT NULL DEFAULT 1,
    ADD COLUMN fee_quote_started_at TIMESTAMPTZ(6);

ALTER TABLE evm_sweep_erc20_plans
    ADD COLUMN plan_generation BIGINT NOT NULL DEFAULT 1,
    ADD COLUMN fee_quote_started_at TIMESTAMPTZ(6);

-- Plan evidence is immutable to the application. Temporarily disable only
-- the owning immutability triggers while the migration gives retained,
-- fee-bearing evidence the most conservative representable start time.
ALTER TABLE evm_sweep_native_plans
    DISABLE TRIGGER evm_sweep_native_plans_immutable;
UPDATE evm_sweep_native_plans
   SET fee_quote_started_at = planned_at
 WHERE fee_mode <> 'none';
ALTER TABLE evm_sweep_native_plans
    ENABLE TRIGGER evm_sweep_native_plans_immutable;

ALTER TABLE evm_sweep_erc20_plans
    DISABLE TRIGGER evm_sweep_erc20_plans_immutable;
UPDATE evm_sweep_erc20_plans
   SET fee_quote_started_at = planned_at
 WHERE fee_policy <> 'none';
ALTER TABLE evm_sweep_erc20_plans
    ENABLE TRIGGER evm_sweep_erc20_plans_immutable;

-- New writers must assign the generation while holding the item lock. Do not
-- silently default future inserts to generation one.
ALTER TABLE evm_sweep_native_plans
    ALTER COLUMN plan_generation DROP DEFAULT,
    DROP CONSTRAINT uq_evm_sweep_native_plans_item,
    ADD CONSTRAINT ck_evm_sweep_native_plans_generation
        CHECK (plan_generation > 0),
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_quote_started_at CHECK (
        (fee_mode = 'none' AND fee_quote_started_at IS NULL) OR
        (fee_mode IN ('legacy','eip1559') AND
         fee_quote_started_at IS NOT NULL AND fee_quote_started_at <= planned_at)
    ),
    ADD CONSTRAINT uq_evm_sweep_native_plans_observation
        UNIQUE (balance_observation_id),
    ADD CONSTRAINT uq_evm_sweep_native_plans_generation
        UNIQUE (evm_sweep_item_id, plan_generation);

ALTER TABLE evm_sweep_erc20_plans
    ALTER COLUMN plan_generation DROP DEFAULT,
    DROP CONSTRAINT uq_evm_sweep_erc20_plans_item,
    ADD CONSTRAINT ck_evm_sweep_erc20_plans_generation
        CHECK (plan_generation > 0),
    ADD CONSTRAINT ck_evm_sweep_erc20_plans_fee_quote_started_at CHECK (
        (fee_policy = 'none' AND fee_quote_started_at IS NULL) OR
        (fee_policy IN ('slow','normal','fast') AND
         fee_quote_started_at IS NOT NULL AND fee_quote_started_at <= planned_at)
    ),
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_observation
        UNIQUE (erc20_balance_observation_id),
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_generation
        UNIQUE (evm_sweep_item_id, plan_generation);

COMMIT;
