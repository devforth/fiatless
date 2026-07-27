BEGIN;

-- Every process initializes the same HD wallet manager independently. The
-- shared index namespace therefore needs a database identity, not a
-- read-then-create convention. Ambiguous custody data is never merged
-- automatically during a migration.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM wallet_meta
        GROUP BY blockchain_id, main_wallet
        HAVING COUNT(*) > 1
    ) THEN
        RAISE EXCEPTION 'duplicate wallet_meta blockchain/main-wallet identities require operator reconciliation'
            USING ERRCODE = '23505';
    END IF;
    IF EXISTS (
        SELECT 1 FROM wallets
        GROUP BY meta_id, address
        HAVING COUNT(*) > 1
    ) THEN
        RAISE EXCEPTION 'duplicate wallet address within one wallet_meta requires operator reconciliation'
            USING ERRCODE = '23505';
    END IF;
END;
$$;

UPDATE wallet_meta SET last_index = 0 WHERE last_index IS NULL;
ALTER TABLE wallet_meta ALTER COLUMN last_index SET DEFAULT 0;
ALTER TABLE wallet_meta ALTER COLUMN last_index SET NOT NULL;

CREATE UNIQUE INDEX uq_wallet_meta_blockchain_main_wallet
    ON wallet_meta (blockchain_id, main_wallet);
CREATE UNIQUE INDEX uq_wallets_meta_address
    ON wallets (meta_id, address);

-- V1 starts with one tenant, but every durable caller and idempotency claim is
-- explicitly project-scoped so future tenancy cannot accidentally alias
-- business commands. Nothing in this migration changes a live writer.
CREATE TABLE projects (
    id UUID PRIMARY KEY,
    slug VARCHAR(100) NOT NULL UNIQUE CHECK (slug = lower(slug) AND btrim(slug) <> ''),
    name VARCHAR(255) NOT NULL CHECK (btrim(name) <> ''),
    status VARCHAR(16) NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'suspended')),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CHECK (updated_at >= created_at)
);

-- API secrets are deliberately absent. key_prefix is a non-secret lookup
-- hint; key_hash is a one-way digest/KDF result. Rotation creates a new row and
-- revokes the old identity instead of replacing key material in place.
CREATE TABLE api_keys (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    name VARCHAR(255) NOT NULL CHECK (btrim(name) <> ''),
    key_prefix VARCHAR(32) NOT NULL UNIQUE CHECK (btrim(key_prefix) <> ''),
    key_hash BYTEA NOT NULL CHECK (octet_length(key_hash) BETWEEN 32 AND 512),
    hash_algorithm VARCHAR(32) NOT NULL CHECK (btrim(hash_algorithm) <> ''),
    scopes JSONB NOT NULL CHECK (
        jsonb_typeof(scopes) = 'array' AND jsonb_array_length(scopes) > 0
    ),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    expires_at TIMESTAMPTZ(6),
    revoked_at TIMESTAMPTZ(6),
    revoked_by VARCHAR(255),
    revocation_reason TEXT,
    last_used_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_api_keys_id_project UNIQUE (id, project_id),
    CONSTRAINT uq_api_keys_project_name UNIQUE (project_id, name),
    CONSTRAINT ck_api_keys_expiry CHECK (expires_at IS NULL OR expires_at > created_at),
    CONSTRAINT ck_api_keys_last_used CHECK (last_used_at IS NULL OR last_used_at >= created_at),
    CONSTRAINT ck_api_keys_revocation CHECK (
        (
            revoked_at IS NULL AND
            revoked_by IS NULL AND
            revocation_reason IS NULL
        ) OR (
            revoked_at IS NOT NULL AND revoked_at >= created_at AND
            revoked_by IS NOT NULL AND btrim(revoked_by) <> '' AND
            revocation_reason IS NOT NULL AND btrim(revocation_reason) <> ''
        )
    ),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_api_keys_project_active
    ON api_keys (project_id, expires_at, id)
    WHERE revoked_at IS NULL;

CREATE FUNCTION protect_api_key_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.key_prefix IS DISTINCT FROM OLD.key_prefix OR
       NEW.key_hash IS DISTINCT FROM OLD.key_hash OR
       NEW.hash_algorithm IS DISTINCT FROM OLD.hash_algorithm OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'API key identity and key digest are immutable; rotate by creating a new key'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER api_keys_identity_immutable
BEFORE UPDATE ON api_keys
FOR EACH ROW EXECUTE FUNCTION protect_api_key_identity();

-- A claim is unique for the whole project. request_hash is the digest of the
-- canonical request, while terminal response fields are the exact replay
-- snapshot. The optional API-key FK includes project_id to reject a caller
-- identity from another tenant.
CREATE TABLE idempotency_keys (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    api_key_id UUID,
    idempotency_key VARCHAR(255) NOT NULL CHECK (btrim(idempotency_key) <> ''),
    operation VARCHAR(255) NOT NULL CHECK (btrim(operation) <> ''),
    request_hash BYTEA NOT NULL CHECK (octet_length(request_hash) = 32),
    request_hash_algorithm VARCHAR(32) NOT NULL DEFAULT 'sha256'
        CHECK (btrim(request_hash_algorithm) <> ''),
    status VARCHAR(16) NOT NULL CHECK (status IN ('processing', 'completed', 'failed')),
    resource_type VARCHAR(100),
    resource_id UUID,
    response_status INTEGER,
    response_headers JSONB,
    response_body JSONB,
    completed_at TIMESTAMPTZ(6),
    expires_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_idempotency_keys_project_key UNIQUE (project_id, idempotency_key),
    CONSTRAINT fk_idempotency_keys_api_key_project
        FOREIGN KEY (api_key_id, project_id)
        REFERENCES api_keys(id, project_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT ck_idempotency_keys_resource CHECK (
        (resource_type IS NULL AND resource_id IS NULL) OR
        (resource_type IS NOT NULL AND btrim(resource_type) <> '' AND resource_id IS NOT NULL)
    ),
    CONSTRAINT ck_idempotency_keys_response_headers CHECK (
        response_headers IS NULL OR jsonb_typeof(response_headers) = 'object'
    ),
    CONSTRAINT ck_idempotency_keys_state CHECK (
        (
            status = 'processing' AND
            completed_at IS NULL AND
            response_status IS NULL AND
            response_headers IS NULL AND
            response_body IS NULL
        ) OR (
            status = 'completed' AND
            completed_at IS NOT NULL AND
            response_status BETWEEN 200 AND 399 AND
            response_headers IS NOT NULL AND
            response_body IS NOT NULL
        ) OR (
            status = 'failed' AND
            completed_at IS NOT NULL AND
            response_status BETWEEN 400 AND 599 AND
            response_headers IS NOT NULL AND
            response_body IS NOT NULL
        )
    ),
    CHECK (completed_at IS NULL OR completed_at >= created_at),
    CHECK (expires_at > created_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_idempotency_keys_expiry ON idempotency_keys (expires_at, id);
CREATE INDEX idx_idempotency_keys_processing
    ON idempotency_keys (created_at, id)
    WHERE status = 'processing';

CREATE FUNCTION protect_idempotency_key_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.api_key_id IS DISTINCT FROM OLD.api_key_id OR
       NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key OR
       NEW.operation IS DISTINCT FROM OLD.operation OR
       NEW.request_hash IS DISTINCT FROM OLD.request_hash OR
       NEW.request_hash_algorithm IS DISTINCT FROM OLD.request_hash_algorithm OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'idempotency claim identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('completed', 'failed') AND (
       NEW.status IS DISTINCT FROM OLD.status OR
       NEW.resource_type IS DISTINCT FROM OLD.resource_type OR
       NEW.resource_id IS DISTINCT FROM OLD.resource_id OR
       NEW.response_status IS DISTINCT FROM OLD.response_status OR
       NEW.response_headers IS DISTINCT FROM OLD.response_headers OR
       NEW.response_body IS DISTINCT FROM OLD.response_body OR
       NEW.completed_at IS DISTINCT FROM OLD.completed_at) THEN
        RAISE EXCEPTION 'terminal idempotency response snapshot is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER idempotency_keys_identity_immutable
BEFORE UPDATE ON idempotency_keys
FOR EACH ROW EXECUTE FUNCTION protect_idempotency_key_identity();

-- Historical ingestion is a bounded one-shot job. The provider cursor is JSONB
-- with no shape restriction: workers must round-trip provider-owned state
-- without interpreting it in shared infrastructure. The upper boundary is a
-- typed object owned by the chain adapter and can be captured exactly once.
CREATE TABLE history_backfill_jobs (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    wallet_id UUID NOT NULL REFERENCES wallets(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    provider VARCHAR(100) NOT NULL CHECK (btrim(provider) <> ''),
    stream VARCHAR(100) NOT NULL CHECK (btrim(stream) <> ''),
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    frozen_upper_boundary JSONB,
    boundary_captured_at TIMESTAMPTZ(6),
    opaque_cursor JSONB NOT NULL DEFAULT '{}'::jsonb,
    allowlist_revision BIGINT NOT NULL CHECK (allowlist_revision > 0),
    status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN (
        'pending', 'running', 'retry', 'completed', 'failed', 'dead', 'cancelled'
    )),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 10 CHECK (max_attempts > 0),
    next_attempt_at TIMESTAMPTZ(6) DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at TIMESTAMPTZ(6),
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    last_error TEXT,
    last_error_at TIMESTAMPTZ(6),
    completed_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_history_backfill_job_generation
        UNIQUE (project_id, wallet_id, provider, stream, generation),
    CONSTRAINT fk_history_backfill_jobs_allowlist
        FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES asset_allowlist_revisions(blockchain_id, revision)
        ON DELETE RESTRICT,
    CONSTRAINT ck_history_backfill_jobs_boundary CHECK (
        (frozen_upper_boundary IS NULL AND boundary_captured_at IS NULL) OR
        (
            frozen_upper_boundary IS NOT NULL AND
            jsonb_typeof(frozen_upper_boundary) = 'object' AND
            boundary_captured_at IS NOT NULL
        )
    ),
    CONSTRAINT ck_history_backfill_jobs_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_history_backfill_jobs_retry CHECK (
        (status IN ('pending', 'retry') AND next_attempt_at IS NOT NULL) OR
        (status NOT IN ('pending', 'retry'))
    ),
    CONSTRAINT ck_history_backfill_jobs_lease CHECK (
        (
            status = 'running' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND
            lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at
        ) OR (
            status <> 'running' AND
            lease_owner IS NULL AND
            lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_history_backfill_jobs_terminal CHECK (
        (
            status IN ('completed', 'failed', 'dead', 'cancelled') AND
            completed_at IS NOT NULL
        ) OR (
            status NOT IN ('completed', 'failed', 'dead', 'cancelled') AND
            completed_at IS NULL
        )
    ),
    CONSTRAINT ck_history_backfill_jobs_completed_boundary CHECK (
        status <> 'completed' OR frozen_upper_boundary IS NOT NULL
    ),
    CONSTRAINT ck_history_backfill_jobs_error CHECK (
        (last_error IS NULL AND last_error_at IS NULL) OR
        (last_error IS NOT NULL AND btrim(last_error) <> '' AND last_error_at IS NOT NULL)
    ),
    CHECK (boundary_captured_at IS NULL OR boundary_captured_at >= created_at),
    CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CHECK (completed_at IS NULL OR completed_at >= created_at),
    CHECK (updated_at >= created_at)
);

-- Ordering columns precede the primary key so a worker can select a stable
-- batch and immediately lock it with FOR UPDATE SKIP LOCKED.
CREATE INDEX idx_history_backfill_jobs_ready
    ON history_backfill_jobs (next_attempt_at, created_at, id)
    WHERE status IN ('pending', 'retry');
CREATE INDEX idx_history_backfill_jobs_expired_lease
    ON history_backfill_jobs (lease_expires_at, id)
    WHERE status = 'running';
CREATE INDEX idx_history_backfill_jobs_wallet
    ON history_backfill_jobs (wallet_id, created_at DESC);

CREATE FUNCTION enforce_history_backfill_wallet_blockchain()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM wallets w
        JOIN wallet_meta wm ON wm.id = w.meta_id
        WHERE w.id = NEW.wallet_id
          AND wm.blockchain_id = NEW.blockchain_id
    ) THEN
        RAISE EXCEPTION 'history backfill wallet % does not belong to blockchain %',
            NEW.wallet_id, NEW.blockchain_id
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER history_backfill_jobs_wallet_blockchain
BEFORE INSERT OR UPDATE OF wallet_id, blockchain_id ON history_backfill_jobs
FOR EACH ROW EXECUTE FUNCTION enforce_history_backfill_wallet_blockchain();

CREATE FUNCTION protect_history_backfill_job_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.status IN ('completed', 'failed', 'dead', 'cancelled') THEN
        RAISE EXCEPTION 'terminal history backfill jobs are immutable; create a new generation'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.stream IS DISTINCT FROM OLD.stream OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'history backfill job identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.frozen_upper_boundary IS NOT NULL AND (
       NEW.frozen_upper_boundary IS DISTINCT FROM OLD.frozen_upper_boundary OR
       NEW.boundary_captured_at IS DISTINCT FROM OLD.boundary_captured_at) THEN
        RAISE EXCEPTION 'history backfill upper boundary is frozen once captured'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER history_backfill_jobs_identity_immutable
BEFORE UPDATE ON history_backfill_jobs
FOR EACH ROW EXECUTE FUNCTION protect_history_backfill_job_identity();

-- Asset activation is independent of the live scanner. One revision freezes a
-- historical boundary, covers every wallet existing at that boundary, and
-- records the exact live checkpoint handoff before becoming active.
-- Migration 3 gives checkpoints a UUID primary key but no composite candidate
-- key. This migration-owned index lets the handoff FK prove that the selected
-- checkpoint belongs to the same blockchain as the activation job.
CREATE UNIQUE INDEX uq_chain_sync_checkpoints_id_blockchain
    ON chain_sync_checkpoints (id, blockchain_id);

CREATE TABLE asset_activation_jobs (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    chain_asset_id UUID NOT NULL,
    allowlist_revision BIGINT NOT NULL CHECK (allowlist_revision > 0),
    frozen_upper_boundary JSONB,
    boundary_captured_at TIMESTAMPTZ(6),
    coverage_total BIGINT CHECK (coverage_total >= 0),
    coverage_completed BIGINT NOT NULL DEFAULT 0 CHECK (coverage_completed >= 0),
    coverage_cursor JSONB NOT NULL DEFAULT '{}'::jsonb,
    coverage_completed_at TIMESTAMPTZ(6),
    live_handoff_checkpoint_id UUID,
    live_handoff_position BIGINT CHECK (live_handoff_position >= 0),
    live_handoff_completed_at TIMESTAMPTZ(6),
    phase VARCHAR(24) NOT NULL DEFAULT 'boundary' CHECK (phase IN (
        'boundary', 'coverage', 'live_handoff', 'complete'
    )),
    status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN (
        'pending', 'running', 'retry', 'active', 'failed', 'dead', 'cancelled'
    )),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 10 CHECK (max_attempts > 0),
    next_attempt_at TIMESTAMPTZ(6) DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at TIMESTAMPTZ(6),
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    last_error TEXT,
    last_error_at TIMESTAMPTZ(6),
    completed_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_asset_activation_jobs_asset_revision UNIQUE (chain_asset_id, allowlist_revision),
    CONSTRAINT fk_asset_activation_jobs_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_asset_activation_jobs_allowlist
        FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES asset_allowlist_revisions(blockchain_id, revision)
        ON DELETE RESTRICT,
    CONSTRAINT fk_asset_activation_jobs_handoff_checkpoint
        FOREIGN KEY (live_handoff_checkpoint_id, blockchain_id)
        REFERENCES chain_sync_checkpoints(id, blockchain_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT ck_asset_activation_jobs_boundary CHECK (
        (frozen_upper_boundary IS NULL AND boundary_captured_at IS NULL) OR
        (
            frozen_upper_boundary IS NOT NULL AND
            jsonb_typeof(frozen_upper_boundary) = 'object' AND
            boundary_captured_at IS NOT NULL
        )
    ),
    CONSTRAINT ck_asset_activation_jobs_coverage CHECK (
        coverage_total IS NULL OR coverage_completed <= coverage_total
    ),
    CONSTRAINT ck_asset_activation_jobs_coverage_complete CHECK (
        coverage_completed_at IS NULL OR (
            coverage_total IS NOT NULL AND coverage_completed = coverage_total
        )
    ),
    CONSTRAINT ck_asset_activation_jobs_handoff CHECK (
        live_handoff_completed_at IS NULL OR (
            live_handoff_checkpoint_id IS NOT NULL AND live_handoff_position IS NOT NULL
        )
    ),
    CONSTRAINT ck_asset_activation_jobs_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_asset_activation_jobs_retry CHECK (
        (status IN ('pending', 'retry') AND next_attempt_at IS NOT NULL) OR
        (status NOT IN ('pending', 'retry'))
    ),
    CONSTRAINT ck_asset_activation_jobs_lease CHECK (
        (
            status = 'running' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND
            lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at
        ) OR (
            status <> 'running' AND
            lease_owner IS NULL AND
            lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_asset_activation_jobs_terminal CHECK (
        (
            status IN ('active', 'failed', 'dead', 'cancelled') AND
            completed_at IS NOT NULL
        ) OR (
            status NOT IN ('active', 'failed', 'dead', 'cancelled') AND
            completed_at IS NULL
        )
    ),
    CONSTRAINT ck_asset_activation_jobs_active CHECK (
        status <> 'active' OR (
            phase = 'complete' AND
            frozen_upper_boundary IS NOT NULL AND
            coverage_total IS NOT NULL AND
            coverage_completed = coverage_total AND
            coverage_completed_at IS NOT NULL AND
            live_handoff_checkpoint_id IS NOT NULL AND
            live_handoff_position IS NOT NULL AND
            live_handoff_completed_at IS NOT NULL
        )
    ),
    CHECK (boundary_captured_at IS NULL OR boundary_captured_at >= created_at),
    CHECK (coverage_completed_at IS NULL OR coverage_completed_at >= created_at),
    CHECK (live_handoff_completed_at IS NULL OR live_handoff_completed_at >= created_at),
    CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CHECK (completed_at IS NULL OR completed_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_asset_activation_jobs_ready
    ON asset_activation_jobs (next_attempt_at, created_at, id)
    WHERE status IN ('pending', 'retry');
CREATE INDEX idx_asset_activation_jobs_expired_lease
    ON asset_activation_jobs (lease_expires_at, id)
    WHERE status = 'running';
CREATE INDEX idx_asset_activation_jobs_blockchain
    ON asset_activation_jobs (blockchain_id, status, created_at DESC);

CREATE FUNCTION protect_asset_activation_job_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.status IN ('active', 'failed', 'dead', 'cancelled') THEN
        RAISE EXCEPTION 'terminal asset activation jobs are immutable; create a new revision'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'asset activation job identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.frozen_upper_boundary IS NOT NULL AND (
       NEW.frozen_upper_boundary IS DISTINCT FROM OLD.frozen_upper_boundary OR
       NEW.boundary_captured_at IS DISTINCT FROM OLD.boundary_captured_at) THEN
        RAISE EXCEPTION 'asset activation upper boundary is frozen once captured'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.coverage_total IS NOT NULL AND NEW.coverage_total IS DISTINCT FROM OLD.coverage_total THEN
        RAISE EXCEPTION 'asset activation wallet coverage total is immutable once captured'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.live_handoff_checkpoint_id IS NOT NULL AND
       NEW.live_handoff_checkpoint_id IS DISTINCT FROM OLD.live_handoff_checkpoint_id THEN
        RAISE EXCEPTION 'asset activation live handoff checkpoint is immutable once captured'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.live_handoff_position IS NOT NULL AND
       NEW.live_handoff_position IS DISTINCT FROM OLD.live_handoff_position THEN
        RAISE EXCEPTION 'asset activation live handoff position is immutable once captured'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER asset_activation_jobs_identity_immutable
BEFORE UPDATE ON asset_activation_jobs
FOR EACH ROW EXECUTE FUNCTION protect_asset_activation_job_identity();

-- The outbox row is inserted in the same transaction as the domain change.
-- deduplication_key is a stable domain key independent of delivery attempts;
-- operational lease/attempt columns are the only mutable portion before the
-- row reaches its terminal published state.
CREATE TABLE outbox_events (
    id UUID PRIMARY KEY,
    project_id UUID REFERENCES projects(id) ON DELETE RESTRICT,
    deduplication_key VARCHAR(512) NOT NULL UNIQUE CHECK (btrim(deduplication_key) <> ''),
    event_type VARCHAR(255) NOT NULL CHECK (btrim(event_type) <> ''),
    aggregate_type VARCHAR(100) NOT NULL CHECK (btrim(aggregate_type) <> ''),
    aggregate_id VARCHAR(255) NOT NULL CHECK (btrim(aggregate_id) <> ''),
    schema_version INTEGER NOT NULL DEFAULT 1 CHECK (schema_version > 0),
    payload JSONB NOT NULL CHECK (jsonb_typeof(payload) = 'object'),
    occurred_at TIMESTAMPTZ(6) NOT NULL,
    available_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    published_at TIMESTAMPTZ(6),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    last_attempt_at TIMESTAMPTZ(6),
    last_error TEXT,
    last_error_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT ck_outbox_events_lease CHECK (
        (
            lease_owner IS NULL AND
            lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        ) OR (
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND
            lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at
        )
    ),
    CONSTRAINT ck_outbox_events_published CHECK (
        published_at IS NULL OR (
            published_at >= created_at AND
            lease_owner IS NULL AND
            lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_outbox_events_error CHECK (
        (last_error IS NULL AND last_error_at IS NULL) OR
        (last_error IS NOT NULL AND btrim(last_error) <> '' AND last_error_at IS NOT NULL)
    ),
    CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CHECK (last_error_at IS NULL OR last_error_at >= created_at)
);

CREATE INDEX idx_outbox_events_ready
    ON outbox_events (available_at, created_at, id)
    INCLUDE (lease_expires_at, attempt_count)
    WHERE published_at IS NULL;
CREATE INDEX idx_outbox_events_expired_lease
    ON outbox_events (lease_expires_at, id)
    WHERE published_at IS NULL AND lease_expires_at IS NOT NULL;
CREATE INDEX idx_outbox_events_aggregate
    ON outbox_events (aggregate_type, aggregate_id, occurred_at DESC);

CREATE FUNCTION protect_outbox_event_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.published_at IS NOT NULL THEN
        RAISE EXCEPTION 'published outbox events are immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.deduplication_key IS DISTINCT FROM OLD.deduplication_key OR
       NEW.event_type IS DISTINCT FROM OLD.event_type OR
       NEW.aggregate_type IS DISTINCT FROM OLD.aggregate_type OR
       NEW.aggregate_id IS DISTINCT FROM OLD.aggregate_id OR
       NEW.schema_version IS DISTINCT FROM OLD.schema_version OR
       NEW.payload IS DISTINCT FROM OLD.payload OR
       NEW.occurred_at IS DISTINCT FROM OLD.occurred_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbox event identity and payload are immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER outbox_events_identity_immutable
BEFORE UPDATE ON outbox_events
FOR EACH ROW EXECUTE FUNCTION protect_outbox_event_identity();

-- Audit records are append-only. before_state, after_state, and metadata must
-- be safe redacted objects; secrets never belong in this table.
CREATE TABLE audit_events (
    id UUID PRIMARY KEY,
    project_id UUID REFERENCES projects(id) ON DELETE RESTRICT,
    api_key_id UUID,
    actor_type VARCHAR(32) NOT NULL CHECK (actor_type IN ('api_key', 'admin_user', 'system', 'worker')),
    actor_id VARCHAR(255) NOT NULL CHECK (btrim(actor_id) <> ''),
    action VARCHAR(255) NOT NULL CHECK (btrim(action) <> ''),
    target_type VARCHAR(100) NOT NULL CHECK (btrim(target_type) <> ''),
    target_id VARCHAR(255) NOT NULL CHECK (btrim(target_id) <> ''),
    request_id VARCHAR(255),
    source_ip INET,
    user_agent TEXT,
    before_state JSONB,
    after_state JSONB,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    occurred_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_audit_events_api_key_project
        FOREIGN KEY (api_key_id, project_id)
        REFERENCES api_keys(id, project_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT ck_audit_events_actor_key CHECK (
        (actor_type = 'api_key' AND api_key_id IS NOT NULL AND project_id IS NOT NULL) OR
        (actor_type <> 'api_key' AND api_key_id IS NULL)
    ),
    CONSTRAINT ck_audit_events_request_id CHECK (
        request_id IS NULL OR btrim(request_id) <> ''
    ),
    CONSTRAINT ck_audit_events_before CHECK (
        before_state IS NULL OR jsonb_typeof(before_state) = 'object'
    ),
    CONSTRAINT ck_audit_events_after CHECK (
        after_state IS NULL OR jsonb_typeof(after_state) = 'object'
    )
);

CREATE INDEX idx_audit_events_project_time
    ON audit_events (project_id, occurred_at DESC, id);
CREATE INDEX idx_audit_events_target_time
    ON audit_events (target_type, target_id, occurred_at DESC);
CREATE INDEX idx_audit_events_request
    ON audit_events (request_id)
    WHERE request_id IS NOT NULL;

CREATE FUNCTION reject_audit_event_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'audit events are append-only'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER audit_events_append_only
BEFORE UPDATE OR DELETE ON audit_events
FOR EACH ROW EXECUTE FUNCTION reject_audit_event_mutation();

COMMENT ON COLUMN api_keys.key_hash IS
    'One-way API-key digest or KDF result only. Plaintext credentials are forbidden.';
COMMENT ON COLUMN history_backfill_jobs.opaque_cursor IS
    'Provider-owned JSONB resume state; shared job infrastructure must round-trip it unchanged.';
COMMENT ON COLUMN history_backfill_jobs.frozen_upper_boundary IS
    'Chain-adapter boundary captured once and never advanced by historical paging.';
COMMENT ON COLUMN asset_activation_jobs.live_handoff_position IS
    'First continuously covered live position after bounded existing-wallet coverage.';
COMMENT ON COLUMN outbox_events.deduplication_key IS
    'Stable domain event identity used to make transactional emission idempotent.';

COMMIT;
