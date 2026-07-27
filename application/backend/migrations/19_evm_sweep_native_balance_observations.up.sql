BEGIN;

-- Migration 19 — immutable native-balance observation evidence.
--
-- The workflow stays in Go. This migration only makes one exact RPC result
-- and its canonical database ceiling durable. It adds no signer, nonce,
-- transaction, hold, or broadcast state.

ALTER TABLE evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_id_blockchain UNIQUE (id, blockchain_id);

CREATE TABLE evm_sweep_balance_observations (
    id                              UUID PRIMARY KEY,
    evm_sweep_item_id               UUID NOT NULL,
    blockchain_id                   UUID NOT NULL,
    checkpoint_id                   UUID NOT NULL,
    checkpoint_version              BIGINT NOT NULL CHECK (checkpoint_version > 0),
    confirmation_policy_id          UUID NOT NULL,
    confirmation_policy_version     BIGINT NOT NULL CHECK (confirmation_policy_version > 0),
    block_id                        UUID NOT NULL,
    block_position                  BIGINT NOT NULL CHECK (block_position >= 0),
    block_hash                      TEXT NOT NULL CHECK (
                                        block_hash ~ '^0x[0-9a-f]{64}$' AND
                                        block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'),
    source_address                  TEXT NOT NULL CHECK (
                                        source_address ~ '^0x[0-9a-f]{40}$' AND
                                        source_address <> '0x0000000000000000000000000000000000000000'),
    eip155_chain_id                 BIGINT NOT NULL CHECK (eip155_chain_id > 0),
    provider                        VARCHAR(100) NOT NULL CHECK (
                                        provider ~ '^[a-z0-9][a-z0-9._-]{0,99}$'),
    confirmed_effects_balance_atomic NUMERIC NOT NULL CHECK (
                                        confirmed_effects_balance_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
                                        confirmed_effects_balance_atomic >= 0 AND
                                        confirmed_effects_balance_atomic = trunc(confirmed_effects_balance_atomic) AND
                                        confirmed_effects_balance_atomic <=
                                            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    node_balance_atomic             NUMERIC NOT NULL CHECK (
                                        node_balance_atomic::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
                                        node_balance_atomic >= 0 AND
                                        node_balance_atomic = trunc(node_balance_atomic) AND
                                        node_balance_atomic <=
                                            115792089237316195423570985008687907853269984665640564039457584007913129639935),
    observed_at                     TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_evm_sweep_balance_observations_item
        FOREIGN KEY (evm_sweep_item_id, blockchain_id)
        REFERENCES evm_sweep_items(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_balance_observations_checkpoint
        FOREIGN KEY (checkpoint_id, blockchain_id)
        REFERENCES chain_sync_checkpoints(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_balance_observations_policy
        FOREIGN KEY (confirmation_policy_id, confirmation_policy_version, blockchain_id)
        REFERENCES confirmation_policies(id, version, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_balance_observations_block
        FOREIGN KEY (block_id, blockchain_id)
        REFERENCES chain_blocks(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT uq_evm_sweep_balance_observations_evidence
        UNIQUE (evm_sweep_item_id, block_id, confirmation_policy_id, confirmation_policy_version)
);

CREATE INDEX idx_evm_sweep_balance_observations_item
    ON evm_sweep_balance_observations (evm_sweep_item_id, observed_at DESC);

CREATE FUNCTION reject_evm_sweep_balance_observation_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep balance observations are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER evm_sweep_balance_observations_immutable
BEFORE UPDATE OR DELETE ON evm_sweep_balance_observations
FOR EACH ROW EXECUTE FUNCTION reject_evm_sweep_balance_observation_mutation();

COMMIT;
