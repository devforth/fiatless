BEGIN;

-- Migration 18 — EVM sweep planning foundation.
--
-- This migration intentionally contains storage, identity, and cross-replica
-- arbitration only. Runtime policy, checkpoint admission, lifecycle decisions,
-- and wallet eligibility live in the transactional Go repository where they
-- can be read and tested as application logic.
--
-- There are deliberately no legs, fee holds, nonces, signed payloads, or
-- broadcast records here. Those money-moving structures must arrive together
-- with their Go owner and immutable execution evidence in a later migration.

CREATE TABLE evm_sweep_sessions (
    id                        UUID PRIMARY KEY,
    project_id                UUID NOT NULL,
    blockchain_id             UUID NOT NULL,
    chain_asset_id            UUID NOT NULL,
    request_token             UUID NOT NULL,
    allowlist_revision        BIGINT NOT NULL CHECK (allowlist_revision > 0),
    sweep_policy_digest       TEXT NOT NULL CHECK (btrim(sweep_policy_digest) <> ''),
    treasury_address          TEXT NOT NULL CHECK (
                                  treasury_address ~ '^0x[0-9a-f]{40}$' AND
                                  treasury_address <> '0x0000000000000000000000000000000000000000'),
    planning_cutoff_at        TIMESTAMPTZ(6) NOT NULL,
    planning_cursor           UUID,
    status                    VARCHAR(32) NOT NULL DEFAULT 'queued'
                                  CHECK (status IN ('queued','planning','planned','failed')),
    lease_owner               VARCHAR(255),
    lease_acquired_at         TIMESTAMPTZ(6),
    lease_expires_at          TIMESTAMPTZ(6),
    lease_fencing_token       BIGINT NOT NULL DEFAULT 0 CHECK (lease_fencing_token >= 0),
    attempt_count             INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts              INTEGER NOT NULL DEFAULT 20 CHECK (max_attempts > 0),
    last_attempt_at           TIMESTAMPTZ(6),
    failure_code              VARCHAR(100),
    created_by                VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    metadata                  JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    created_at                TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at                TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_evm_sweep_sessions_project
        FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_sessions_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT uq_evm_sweep_sessions_request UNIQUE (project_id, request_token),
    CONSTRAINT uq_evm_sweep_sessions_identity
        UNIQUE (id, project_id, blockchain_id, chain_asset_id),
    CONSTRAINT ck_evm_sweep_sessions_lease CHECK (
        (
            status = 'planning' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at AND
            lease_fencing_token > 0 AND attempt_count > 0 AND last_attempt_at IS NOT NULL
        ) OR (
            status <> 'planning' AND
            lease_owner IS NULL AND lease_acquired_at IS NULL AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_evm_sweep_sessions_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_evm_sweep_sessions_cutoff CHECK (planning_cutoff_at <= created_at),
    CONSTRAINT ck_evm_sweep_sessions_failure CHECK (
        (status = 'failed' AND failure_code IS NOT NULL AND btrim(failure_code) <> '') OR
        (status <> 'failed' AND failure_code IS NULL)
    ),
    CONSTRAINT ck_evm_sweep_sessions_updated CHECK (updated_at >= created_at)
);

CREATE INDEX idx_evm_sweep_sessions_project
    ON evm_sweep_sessions (project_id, status, blockchain_id, chain_asset_id);
CREATE INDEX idx_evm_sweep_sessions_claim
    ON evm_sweep_sessions (blockchain_id, status, lease_expires_at, created_at, id)
    WHERE status IN ('queued','planning');
CREATE UNIQUE INDEX uq_evm_sweep_sessions_active_asset
    ON evm_sweep_sessions (project_id, blockchain_id, chain_asset_id)
    WHERE status IN ('queued','planning','planned');

CREATE TABLE evm_sweep_items (
    id                        UUID PRIMARY KEY,
    session_id                UUID NOT NULL,
    project_id                UUID NOT NULL,
    blockchain_id             UUID NOT NULL,
    chain_asset_id            UUID NOT NULL,
    deposit_wallet_id         UUID NOT NULL,
    source_address            TEXT NOT NULL CHECK (
                                  source_address ~ '^0x[0-9a-f]{40}$' AND
                                  source_address <> '0x0000000000000000000000000000000000000000'),
    derivation_path           TEXT NOT NULL CHECK (btrim(derivation_path) <> ''),
    status                    VARCHAR(32) NOT NULL DEFAULT 'queued'
                                  CHECK (status IN ('queued','skipped','cancelled')),
    skip_reason_code          VARCHAR(100),
    metadata                  JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    created_at                TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at                TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_evm_sweep_items_session
        FOREIGN KEY (session_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES evm_sweep_sessions(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_items_wallet
        FOREIGN KEY (deposit_wallet_id, project_id, blockchain_id)
        REFERENCES deposit_wallets(id, project_id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT uq_evm_sweep_items_session_wallet UNIQUE (session_id, deposit_wallet_id),
    CONSTRAINT ck_evm_sweep_items_skip CHECK (
        (status = 'skipped' AND skip_reason_code IS NOT NULL AND btrim(skip_reason_code) <> '') OR
        (status <> 'skipped' AND skip_reason_code IS NULL)
    ),
    CONSTRAINT ck_evm_sweep_items_updated CHECK (updated_at >= created_at)
);

-- This partial unique index is the database-owned source-address mutex. It is
-- the one item lifecycle rule that must arbitrate concurrent native and token
-- planners across replicas.
CREATE UNIQUE INDEX uq_evm_sweep_items_active_lane
    ON evm_sweep_items (blockchain_id, source_address)
    WHERE status = 'queued';
CREATE INDEX idx_evm_sweep_items_session
    ON evm_sweep_items (session_id, status, id);

COMMIT;
