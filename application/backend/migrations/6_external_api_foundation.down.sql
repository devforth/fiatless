BEGIN;

DROP TRIGGER IF EXISTS withdrawals_confirmation_project_guard ON withdrawals;
DROP FUNCTION IF EXISTS validate_withdrawal_confirmation_project_link();

DROP TRIGGER IF EXISTS project_chain_transactions_immutable ON project_chain_transactions;
DROP FUNCTION IF EXISTS reject_project_chain_transaction_mutation();
DROP TABLE IF EXISTS project_chain_transactions;

DROP TRIGGER IF EXISTS withdrawals_identity_lifecycle_guard ON withdrawals;
DROP FUNCTION IF EXISTS protect_withdrawal_identity_and_lifecycle();
DROP TRIGGER IF EXISTS withdrawals_asset_amount_guard ON withdrawals;
DROP FUNCTION IF EXISTS validate_withdrawal_asset_and_amount();
DROP TABLE IF EXISTS withdrawals;

DROP TRIGGER IF EXISTS deposit_requested_assets_immutable ON deposit_wallet_requested_assets;
DROP FUNCTION IF EXISTS reject_deposit_requested_asset_mutation();
DROP TRIGGER IF EXISTS deposit_requested_assets_state_guard ON deposit_wallet_requested_assets;
DROP FUNCTION IF EXISTS validate_deposit_requested_asset_state();
DROP TABLE IF EXISTS deposit_wallet_requested_assets;

DROP TRIGGER IF EXISTS deposit_wallets_identity_guard ON deposit_wallets;
DROP FUNCTION IF EXISTS protect_deposit_wallet_identity();
DROP TRIGGER IF EXISTS deposit_wallets_attachment_guard ON deposit_wallets;
DROP FUNCTION IF EXISTS validate_deposit_wallet_attachment();
DROP TABLE IF EXISTS deposit_wallets;

DROP TABLE IF EXISTS chain_asset_states;

DROP INDEX IF EXISTS idx_chain_assets_coin;
ALTER TABLE chain_assets DROP CONSTRAINT IF EXISTS fk_chain_assets_coin;
ALTER TABLE chain_assets DROP COLUMN IF EXISTS coin_id;

-- Retain a live project rather than cascading operational data. A pristine
-- migration round-trip removes the deterministic row; any durable use makes
-- ownership explicit and intentionally keeps it.
DELETE FROM projects project
WHERE project.id = '00000000-0000-0000-0000-000000000001'
  AND project.metadata @> '{"provisioned_by":"migration:6_external_api_foundation"}'::jsonb
  AND NOT EXISTS (SELECT 1 FROM api_keys row WHERE row.project_id = project.id)
  AND NOT EXISTS (SELECT 1 FROM idempotency_keys row WHERE row.project_id = project.id)
  AND NOT EXISTS (SELECT 1 FROM history_backfill_jobs row WHERE row.project_id = project.id)
  AND NOT EXISTS (SELECT 1 FROM asset_activation_jobs row WHERE row.project_id = project.id)
  AND NOT EXISTS (SELECT 1 FROM outbox_events row WHERE row.project_id = project.id)
  AND NOT EXISTS (SELECT 1 FROM audit_events row WHERE row.project_id = project.id);

COMMIT;
