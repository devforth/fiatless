BEGIN;

-- The legacy EVM sweep path broadcasts before durable signed evidence and has
-- no crash/reconciliation/finality contract. Keep every EIP-155 asset
-- fail-closed until the durable v1 sweep engine is explicitly activated.
UPDATE chain_asset_states AS state
   SET sweep_enabled = FALSE,
       updated_at = clock_timestamp()
  FROM chain_runtime_identities AS runtime
 WHERE runtime.blockchain_id = state.blockchain_id
   AND runtime.namespace = 'eip155'
   AND state.sweep_enabled = TRUE;

COMMIT;
