BEGIN;

-- Refuse to remove the planning substrate while capability is advertised or
-- a planner still owns nonterminal work. Runtime writers lock a sweep session
-- before mutable chain policy, so downgrade takes the same order and closes
-- both the deadlock and check-then-drop races.
LOCK TABLE evm_sweep_sessions, evm_sweep_items IN ACCESS EXCLUSIVE MODE;
LOCK TABLE chains, blockchains, chain_runtime_identities, chain_asset_states
    IN SHARE ROW EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM chain_asset_states AS state
          JOIN chain_assets AS asset
            ON asset.id = state.chain_asset_id
           AND asset.blockchain_id = state.blockchain_id
          JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id
          JOIN chains AS chain ON chain.id = blockchain.chain_id
         WHERE state.sweep_enabled
           AND (
               chain.code IN ('ethereum','bsc') OR
               chain.code ~ '^evm-[1-9][0-9]*$' OR
               EXISTS (
                   SELECT 1
                     FROM chain_runtime_identities AS runtime
                    WHERE runtime.blockchain_id = state.blockchain_id
                      AND runtime.namespace = 'eip155'
               )
           )
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 18 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM evm_sweep_sessions
         WHERE status <> 'failed'
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 18 while nonterminal sweep sessions exist'
            USING ERRCODE = '55000';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM evm_sweep_items
         WHERE status NOT IN ('skipped','cancelled')
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 18 while nonterminal sweep items exist'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TABLE evm_sweep_items;
DROP TABLE evm_sweep_sessions;

COMMIT;
