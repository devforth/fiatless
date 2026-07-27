BEGIN;

DROP TRIGGER IF EXISTS chain_ingest_conflicts_identity_immutable ON chain_ingest_conflicts;
DROP FUNCTION IF EXISTS protect_chain_ingest_conflict_identity();
DROP TABLE IF EXISTS chain_ingest_conflicts;

DROP TRIGGER IF EXISTS chain_event_observations_identity_immutable ON chain_event_observations;
DROP FUNCTION IF EXISTS protect_chain_event_observation_identity();
DROP TABLE IF EXISTS chain_event_observations;

ALTER TABLE chain_sync_checkpoints
    DROP CONSTRAINT IF EXISTS ck_chain_sync_checkpoints_scan_health,
    DROP CONSTRAINT IF EXISTS ck_chain_sync_checkpoints_heads,
    DROP CONSTRAINT IF EXISTS ck_chain_sync_checkpoints_lease,
    DROP COLUMN IF EXISTS halt_reason,
    DROP COLUMN IF EXISTS halted_at,
    DROP COLUMN IF EXISTS scanner_lag,
    DROP COLUMN IF EXISTS scanner_stale,
    DROP COLUMN IF EXISTS last_successful_scan_at,
    DROP COLUMN IF EXISTS node_heads_observed_at,
    DROP COLUMN IF EXISTS finalized_hash,
    DROP COLUMN IF EXISTS finalized_position,
    DROP COLUMN IF EXISTS safe_hash,
    DROP COLUMN IF EXISTS safe_position,
    DROP COLUMN IF EXISTS observed_hash,
    DROP COLUMN IF EXISTS observed_position,
    DROP COLUMN IF EXISTS lease_acquired_at,
    ADD CONSTRAINT ck_chain_sync_checkpoints_lease CHECK (
        (lease_owner IS NULL AND lease_expires_at IS NULL) OR
        (lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND lease_expires_at IS NOT NULL)
    );

DROP INDEX IF EXISTS idx_history_backfill_jobs_ready;
CREATE INDEX idx_history_backfill_jobs_ready
    ON history_backfill_jobs (next_attempt_at, created_at, id)
    WHERE status IN ('pending', 'retry');

DROP TRIGGER IF EXISTS history_backfill_jobs_deposit_wallet_identity ON history_backfill_jobs;
DROP FUNCTION IF EXISTS enforce_history_backfill_deposit_wallet_identity();
DROP TRIGGER IF EXISTS history_backfill_jobs_require_assets ON history_backfill_jobs;
DROP FUNCTION IF EXISTS validate_history_backfill_job_asset_snapshot();
DROP TRIGGER IF EXISTS history_backfill_job_assets_immutable ON history_backfill_job_assets;
DROP FUNCTION IF EXISTS reject_history_backfill_job_asset_mutation();
DROP TABLE IF EXISTS history_backfill_job_assets;

ALTER TABLE history_backfill_jobs
    DROP CONSTRAINT IF EXISTS ck_history_backfill_jobs_protocol,
    DROP CONSTRAINT IF EXISTS fk_history_backfill_jobs_deposit_wallet,
    DROP CONSTRAINT IF EXISTS uq_history_backfill_jobs_id_deposit_blockchain,
    DROP COLUMN IF EXISTS delivery_count,
    DROP COLUMN IF EXISTS deposit_wallet_id,
    DROP COLUMN IF EXISTS job_protocol;

ALTER TABLE deposit_wallet_requested_assets
    DROP CONSTRAINT IF EXISTS uq_deposit_requested_assets_snapshot;
ALTER TABLE deposit_wallets
    DROP CONSTRAINT IF EXISTS uq_deposit_wallets_id_project_blockchain;

COMMIT;
