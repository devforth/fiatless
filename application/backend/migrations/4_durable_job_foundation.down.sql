BEGIN;

DROP INDEX IF EXISTS uq_wallets_meta_address;
DROP INDEX IF EXISTS uq_wallet_meta_blockchain_main_wallet;
ALTER TABLE wallet_meta ALTER COLUMN last_index DROP NOT NULL;
ALTER TABLE wallet_meta ALTER COLUMN last_index DROP DEFAULT;

DROP TRIGGER IF EXISTS audit_events_append_only ON audit_events;
DROP TRIGGER IF EXISTS outbox_events_identity_immutable ON outbox_events;
DROP TRIGGER IF EXISTS asset_activation_jobs_identity_immutable ON asset_activation_jobs;
DROP TRIGGER IF EXISTS history_backfill_jobs_identity_immutable ON history_backfill_jobs;
DROP TRIGGER IF EXISTS history_backfill_jobs_wallet_blockchain ON history_backfill_jobs;
DROP TRIGGER IF EXISTS idempotency_keys_identity_immutable ON idempotency_keys;
DROP TRIGGER IF EXISTS api_keys_identity_immutable ON api_keys;

DROP TABLE IF EXISTS audit_events;
DROP TABLE IF EXISTS outbox_events;
DROP TABLE IF EXISTS asset_activation_jobs;
DROP TABLE IF EXISTS history_backfill_jobs;
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS api_keys;
DROP TABLE IF EXISTS projects;

DROP INDEX IF EXISTS uq_chain_sync_checkpoints_id_blockchain;

DROP FUNCTION IF EXISTS reject_audit_event_mutation();
DROP FUNCTION IF EXISTS protect_outbox_event_identity();
DROP FUNCTION IF EXISTS protect_asset_activation_job_identity();
DROP FUNCTION IF EXISTS protect_history_backfill_job_identity();
DROP FUNCTION IF EXISTS enforce_history_backfill_wallet_blockchain();
DROP FUNCTION IF EXISTS protect_idempotency_key_identity();
DROP FUNCTION IF EXISTS protect_api_key_identity();

COMMIT;
