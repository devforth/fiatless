BEGIN;

-- Serialize with the Go writer's session -> authority -> item -> evidence
-- order, then refuse to erase live capability or retained audit evidence.
LOCK TABLE evm_sweep_sessions, evm_sweep_items,
           evm_sweep_balance_observations IN ACCESS EXCLUSIVE MODE;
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
        RAISE EXCEPTION 'cannot downgrade migration 19 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;

    IF EXISTS (SELECT 1 FROM evm_sweep_balance_observations) THEN
        RAISE EXCEPTION 'cannot downgrade migration 19 while sweep balance evidence exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TABLE evm_sweep_balance_observations;
DROP FUNCTION reject_evm_sweep_balance_observation_mutation();
ALTER TABLE evm_sweep_items DROP CONSTRAINT uq_evm_sweep_items_id_blockchain;

COMMIT;
