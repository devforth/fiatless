BEGIN;

-- Serialize with the established session -> item -> observation -> plan ->
-- dependent-leg downgrade order. Refuse to discard either live capability or
-- immutable generation/quote evidence.
LOCK TABLE evm_sweep_sessions, evm_sweep_items,
           evm_sweep_balance_observations, evm_sweep_native_plans,
           evm_sweep_erc20_balance_observations, evm_sweep_erc20_plans,
           evm_sweep_erc20_plan_legs IN ACCESS EXCLUSIVE MODE;
LOCK TABLE chain_asset_states, chain_runtime_identities IN SHARE ROW EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM chain_asset_states AS state
         WHERE state.sweep_enabled
           AND EXISTS (
               SELECT 1
                 FROM chain_runtime_identities AS runtime
                WHERE runtime.blockchain_id = state.blockchain_id
                  AND runtime.namespace = 'eip155'
           )
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 23 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;

    IF EXISTS (SELECT 1 FROM evm_sweep_native_plans) THEN
        RAISE EXCEPTION 'cannot downgrade migration 23 while native sweep plan evidence exists'
            USING ERRCODE = '55000';
    END IF;

    IF EXISTS (SELECT 1 FROM evm_sweep_erc20_plans) OR
       EXISTS (SELECT 1 FROM evm_sweep_erc20_plan_legs) THEN
        RAISE EXCEPTION 'cannot downgrade migration 23 while ERC-20 sweep plan evidence exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

ALTER TABLE evm_sweep_native_plans
    DROP CONSTRAINT uq_evm_sweep_native_plans_generation,
    DROP CONSTRAINT uq_evm_sweep_native_plans_observation,
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_quote_started_at,
    DROP CONSTRAINT ck_evm_sweep_native_plans_generation,
    ADD CONSTRAINT uq_evm_sweep_native_plans_item UNIQUE (evm_sweep_item_id),
    DROP COLUMN fee_quote_started_at,
    DROP COLUMN plan_generation;

ALTER TABLE evm_sweep_erc20_plans
    DROP CONSTRAINT uq_evm_sweep_erc20_plans_generation,
    DROP CONSTRAINT uq_evm_sweep_erc20_plans_observation,
    DROP CONSTRAINT ck_evm_sweep_erc20_plans_fee_quote_started_at,
    DROP CONSTRAINT ck_evm_sweep_erc20_plans_generation,
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_item UNIQUE (evm_sweep_item_id),
    DROP COLUMN fee_quote_started_at,
    DROP COLUMN plan_generation;

COMMIT;
