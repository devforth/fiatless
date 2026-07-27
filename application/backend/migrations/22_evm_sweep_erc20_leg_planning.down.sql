BEGIN;

-- Match the Go writer's session -> authority/checkpoint -> item -> observation
-- -> plan -> leg order, then refuse to erase live capability or evidence.
LOCK TABLE evm_sweep_sessions, evm_sweep_items,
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
        RAISE EXCEPTION 'cannot downgrade migration 22 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;

    IF EXISTS (SELECT 1 FROM evm_sweep_erc20_plans) OR
       EXISTS (SELECT 1 FROM evm_sweep_erc20_plan_legs) THEN
        RAISE EXCEPTION 'cannot downgrade migration 22 while ERC-20 sweep plan evidence exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TABLE evm_sweep_erc20_plan_legs;
DROP TABLE evm_sweep_erc20_plans;
DROP FUNCTION reject_evm_sweep_erc20_plan_leg_mutation();
DROP FUNCTION reject_evm_sweep_erc20_plan_mutation();

COMMIT;
