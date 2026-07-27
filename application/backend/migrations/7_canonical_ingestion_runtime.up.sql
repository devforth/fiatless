BEGIN;

-- A history job belongs to the project-owned deposit resource explicitly. The
-- legacy wallet UUID currently equals the deposit UUID, but correctness must
-- not rely on that implementation detail. Rows created by the unshipped
-- migration-4 prototype remain protocol 0 and are never claimable by the V1
-- worker; every newly inserted row must use protocol 1 and explicit ownership.
ALTER TABLE deposit_wallets
    ADD CONSTRAINT uq_deposit_wallets_id_project_blockchain
    UNIQUE (id, project_id, blockchain_id);

ALTER TABLE deposit_wallet_requested_assets
    ADD CONSTRAINT uq_deposit_requested_assets_snapshot
    UNIQUE (deposit_wallet_id, chain_asset_id, blockchain_id, allowlist_revision);

ALTER TABLE history_backfill_jobs
    ADD COLUMN job_protocol SMALLINT NOT NULL DEFAULT 0 CHECK (job_protocol IN (0, 1)),
    ADD COLUMN deposit_wallet_id UUID,
    ADD COLUMN delivery_count BIGINT NOT NULL DEFAULT 0 CHECK (delivery_count >= 0),
    ADD CONSTRAINT uq_history_backfill_jobs_id_deposit_blockchain
        UNIQUE (id, deposit_wallet_id, blockchain_id),
    ADD CONSTRAINT fk_history_backfill_jobs_deposit_wallet
        FOREIGN KEY (deposit_wallet_id, project_id, blockchain_id)
        REFERENCES deposit_wallets(id, project_id, blockchain_id)
        ON DELETE RESTRICT,
    ADD CONSTRAINT ck_history_backfill_jobs_protocol CHECK (
        (job_protocol = 0 AND deposit_wallet_id IS NULL) OR
        (
            job_protocol = 1 AND deposit_wallet_id IS NOT NULL AND
            frozen_upper_boundary IS NOT NULL AND boundary_captured_at IS NOT NULL
        )
    );

COMMENT ON COLUMN history_backfill_jobs.attempt_count IS
    'Consecutive failed deliveries. A successful page resets this value to zero.';
COMMENT ON COLUMN history_backfill_jobs.delivery_count IS
    'Total claimed page deliveries; unlike attempt_count this value is never an exhaustion budget.';

-- Every stream pins the exact requested assets and their allowlist revisions.
-- This is relational rather than opaque JSON so a retry cannot reinterpret a
-- changed token contract, mint, issuer, or decimal policy.
CREATE TABLE history_backfill_job_assets (
    history_backfill_job_id UUID NOT NULL,
    deposit_wallet_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    chain_asset_id UUID NOT NULL,
    allowlist_revision BIGINT NOT NULL CHECK (allowlist_revision > 0),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (history_backfill_job_id, chain_asset_id),
    CONSTRAINT fk_history_job_assets_job
        FOREIGN KEY (history_backfill_job_id, deposit_wallet_id, blockchain_id)
        REFERENCES history_backfill_jobs(id, deposit_wallet_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_history_job_assets_requested_snapshot
        FOREIGN KEY (deposit_wallet_id, chain_asset_id, blockchain_id, allowlist_revision)
        REFERENCES deposit_wallet_requested_assets(
            deposit_wallet_id, chain_asset_id, blockchain_id, allowlist_revision
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_history_job_assets_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id)
        ON DELETE RESTRICT
);

CREATE INDEX idx_history_job_assets_asset
    ON history_backfill_job_assets (blockchain_id, chain_asset_id, history_backfill_job_id);

CREATE FUNCTION reject_history_backfill_job_asset_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'history backfill job asset snapshots are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER history_backfill_job_assets_immutable
BEFORE UPDATE OR DELETE ON history_backfill_job_assets
FOR EACH ROW EXECUTE FUNCTION reject_history_backfill_job_asset_mutation();

CREATE FUNCTION validate_history_backfill_job_asset_snapshot()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.job_protocol = 0 THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM history_backfill_job_assets snapshot
        WHERE snapshot.history_backfill_job_id = NEW.id
    ) THEN
        RAISE EXCEPTION 'history backfill job % has no immutable asset snapshot', NEW.id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE CONSTRAINT TRIGGER history_backfill_jobs_require_assets
AFTER INSERT OR UPDATE ON history_backfill_jobs
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION validate_history_backfill_job_asset_snapshot();

CREATE FUNCTION enforce_history_backfill_deposit_wallet_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'INSERT' AND NEW.job_protocol <> 1 THEN
        RAISE EXCEPTION 'new history jobs must use canonical protocol 1'
            USING ERRCODE = '23514';
    END IF;
    IF TG_OP = 'UPDATE' AND (
        NEW.job_protocol IS DISTINCT FROM OLD.job_protocol OR
        NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id
    ) THEN
        RAISE EXCEPTION 'history job protocol and deposit ownership are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.job_protocol = 0 THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM deposit_wallets deposit
        WHERE deposit.id = NEW.deposit_wallet_id
          AND deposit.project_id = NEW.project_id
          AND deposit.blockchain_id = NEW.blockchain_id
          AND deposit.wallet_id = NEW.wallet_id
          AND deposit.status = 'active'
    ) THEN
        RAISE EXCEPTION 'history job deposit wallet is not the active attached legacy wallet'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER history_backfill_jobs_deposit_wallet_identity
BEFORE INSERT OR UPDATE
ON history_backfill_jobs
FOR EACH ROW EXECUTE FUNCTION enforce_history_backfill_deposit_wallet_identity();

DROP INDEX idx_history_backfill_jobs_ready;
CREATE INDEX idx_history_backfill_jobs_ready
    ON history_backfill_jobs (
        blockchain_id, provider, stream, next_attempt_at, created_at, id
    )
    WHERE job_protocol = 1 AND status IN ('pending', 'retry');

-- Live scanners publish only continuously verified heads. API confirmation
-- progress reads these persisted values and never a browser timer or raw node
-- latest height. Nullable heads let a newly provisioned checkpoint fail closed
-- until its first successful probe.
ALTER TABLE chain_sync_checkpoints
    DROP CONSTRAINT ck_chain_sync_checkpoints_lease,
    ADD COLUMN lease_acquired_at TIMESTAMPTZ(6),
    ADD COLUMN observed_position BIGINT CHECK (observed_position >= 0),
    ADD COLUMN observed_hash TEXT,
    ADD COLUMN safe_position BIGINT CHECK (safe_position >= 0),
    ADD COLUMN safe_hash TEXT,
    ADD COLUMN finalized_position BIGINT CHECK (finalized_position >= 0),
    ADD COLUMN finalized_hash TEXT,
    ADD COLUMN node_heads_observed_at TIMESTAMPTZ(6),
    ADD COLUMN last_successful_scan_at TIMESTAMPTZ(6),
    ADD COLUMN scanner_stale BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN scanner_lag BIGINT CHECK (scanner_lag >= 0),
    ADD COLUMN halted_at TIMESTAMPTZ(6),
    ADD COLUMN halt_reason VARCHAR(100),
    ADD CONSTRAINT ck_chain_sync_checkpoints_lease CHECK (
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
    ADD CONSTRAINT ck_chain_sync_checkpoints_heads CHECK (
        (
            observed_position IS NULL AND observed_hash IS NULL AND
            safe_position IS NULL AND safe_hash IS NULL AND
            finalized_position IS NULL AND finalized_hash IS NULL AND
            node_heads_observed_at IS NULL
        ) OR (
            observed_position IS NOT NULL AND
            observed_hash IS NOT NULL AND btrim(observed_hash) <> '' AND
            node_heads_observed_at IS NOT NULL AND
            (safe_position IS NULL OR (
                safe_hash IS NOT NULL AND btrim(safe_hash) <> '' AND
                safe_position <= observed_position
            )) AND
            (finalized_position IS NULL OR (
                finalized_hash IS NOT NULL AND btrim(finalized_hash) <> '' AND
                finalized_position <= COALESCE(safe_position, observed_position)
            )) AND
            (safe_position IS NOT NULL OR safe_hash IS NULL) AND
            (finalized_position IS NOT NULL OR finalized_hash IS NULL)
        )
    ),
    ADD CONSTRAINT ck_chain_sync_checkpoints_scan_health CHECK (
        (last_successful_scan_at IS NULL OR node_heads_observed_at IS NOT NULL) AND
        (
            halted_at IS NULL AND halt_reason IS NULL OR
            halted_at IS NOT NULL AND halt_reason IS NOT NULL AND btrim(halt_reason) <> ''
        )
    );

COMMENT ON COLUMN chain_sync_checkpoints.next_position IS
    'Next contiguous position. A wallet history boundary is frozen as next_position - 1 while this row is locked.';
COMMENT ON COLUMN chain_sync_checkpoints.scanner_stale IS
    'True until a scanner has persisted a recent, continuously verified canonical head.';

-- History and live lanes converge on chain_events, while this table retains
-- each provenance observation and the normalized content digest used to prove
-- that an overlap is identical rather than merely deduplicated.
CREATE TABLE chain_event_observations (
    id UUID PRIMARY KEY,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    chain_event_id UUID NOT NULL,
    source VARCHAR(16) NOT NULL CHECK (source IN ('node', 'indexer')),
    provider VARCHAR(100) NOT NULL CHECK (btrim(provider) <> ''),
    observation_key TEXT NOT NULL CHECK (btrim(observation_key) <> ''),
    block_position BIGINT NOT NULL CHECK (block_position >= 0),
    block_hash TEXT NOT NULL CHECK (btrim(block_hash) <> ''),
    content_hash BYTEA NOT NULL CHECK (octet_length(content_hash) = 32),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    first_observed_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_observed_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_chain_event_observations_event
        FOREIGN KEY (chain_event_id, blockchain_id)
        REFERENCES chain_events(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT uq_chain_event_observations_identity
        UNIQUE (blockchain_id, chain_event_id, source, provider, observation_key),
    CHECK (last_observed_at >= first_observed_at)
);

CREATE INDEX idx_chain_event_observations_event
    ON chain_event_observations (chain_event_id, source, first_observed_at);

CREATE FUNCTION protect_chain_event_observation_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_event_id IS DISTINCT FROM OLD.chain_event_id OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.observation_key IS DISTINCT FROM OLD.observation_key OR
       NEW.block_position IS DISTINCT FROM OLD.block_position OR
       NEW.block_hash IS DISTINCT FROM OLD.block_hash OR
       NEW.content_hash IS DISTINCT FROM OLD.content_hash OR
       NEW.first_observed_at IS DISTINCT FROM OLD.first_observed_at THEN
        RAISE EXCEPTION 'chain event observation identity/content is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER chain_event_observations_identity_immutable
BEFORE UPDATE ON chain_event_observations
FOR EACH ROW EXECUTE FUNCTION protect_chain_event_observation_identity();

-- A mismatch is durable operator work. The canonical writer creates this row
-- in a separate transaction after its page/block transaction rolls back, then
-- leaves the checkpoint/history cursor unchanged.
CREATE TABLE chain_ingest_conflicts (
    id UUID PRIMARY KEY,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    event_key TEXT NOT NULL CHECK (btrim(event_key) <> ''),
    incumbent_source VARCHAR(16) NOT NULL CHECK (incumbent_source IN ('node', 'indexer')),
    observed_source VARCHAR(16) NOT NULL CHECK (observed_source IN ('node', 'indexer')),
    incumbent_content_hash BYTEA NOT NULL CHECK (octet_length(incumbent_content_hash) = 32),
    observed_content_hash BYTEA NOT NULL CHECK (octet_length(observed_content_hash) = 32),
    status VARCHAR(16) NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'resolved', 'rejected')),
    details JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(details) = 'object'),
    detected_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resolved_at TIMESTAMPTZ(6),
    resolved_by VARCHAR(255),
    resolution TEXT,
    CONSTRAINT ck_chain_ingest_conflicts_resolution CHECK (
        (
            status = 'open' AND resolved_at IS NULL AND
            resolved_by IS NULL AND resolution IS NULL
        ) OR (
            status IN ('resolved', 'rejected') AND
            resolved_at IS NOT NULL AND
            resolved_by IS NOT NULL AND btrim(resolved_by) <> '' AND
            resolution IS NOT NULL AND btrim(resolution) <> ''
        )
    ),
    CHECK (resolved_at IS NULL OR resolved_at >= detected_at),
    CHECK (incumbent_content_hash <> observed_content_hash)
);

CREATE UNIQUE INDEX uq_chain_ingest_conflicts_open_event
    ON chain_ingest_conflicts (blockchain_id, event_key)
    WHERE status = 'open';
CREATE INDEX idx_chain_ingest_conflicts_status
    ON chain_ingest_conflicts (status, detected_at, id);

CREATE FUNCTION protect_chain_ingest_conflict_identity()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.status <> 'open' THEN
        RAISE EXCEPTION 'resolved ingest conflicts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.event_key IS DISTINCT FROM OLD.event_key OR
       NEW.incumbent_source IS DISTINCT FROM OLD.incumbent_source OR
       NEW.observed_source IS DISTINCT FROM OLD.observed_source OR
       NEW.incumbent_content_hash IS DISTINCT FROM OLD.incumbent_content_hash OR
       NEW.observed_content_hash IS DISTINCT FROM OLD.observed_content_hash OR
       NEW.details IS DISTINCT FROM OLD.details OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at THEN
        RAISE EXCEPTION 'ingest conflict evidence is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER chain_ingest_conflicts_identity_immutable
BEFORE UPDATE ON chain_ingest_conflicts
FOR EACH ROW EXECUTE FUNCTION protect_chain_ingest_conflict_identity();

COMMIT;
