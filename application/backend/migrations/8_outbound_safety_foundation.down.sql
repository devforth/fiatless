BEGIN;

DROP TRIGGER IF EXISTS outbound_reconciliation_cases_identity_guard ON outbound_reconciliation_cases;
DROP TRIGGER IF EXISTS outbound_reconciliation_cases_insert_guard ON outbound_reconciliation_cases;
DROP TABLE IF EXISTS outbound_reconciliation_cases;
DROP FUNCTION IF EXISTS protect_outbound_reconciliation_case();
DROP FUNCTION IF EXISTS validate_new_outbound_reconciliation_case();

DROP TRIGGER IF EXISTS outbound_broadcast_attempts_identity_guard ON outbound_broadcast_attempts;
DROP TRIGGER IF EXISTS outbound_broadcast_attempts_insert_guard ON outbound_broadcast_attempts;
DROP TABLE IF EXISTS outbound_broadcast_attempts;
DROP FUNCTION IF EXISTS protect_outbound_broadcast_attempt();
DROP FUNCTION IF EXISTS validate_new_outbound_broadcast_attempt();

DROP TRIGGER IF EXISTS signed_transaction_intents_immutable ON signed_transaction_intents;
DROP TRIGGER IF EXISTS signed_transaction_intents_insert_guard ON signed_transaction_intents;
DROP TABLE IF EXISTS signed_transaction_intents;
DROP FUNCTION IF EXISTS reject_signed_transaction_intent_mutation();
DROP FUNCTION IF EXISTS validate_signed_transaction_intent();

DROP TRIGGER IF EXISTS evm_nonce_allocations_identity_guard ON evm_nonce_allocations;
DROP TRIGGER IF EXISTS evm_nonce_allocations_allocator ON evm_nonce_allocations;
DROP TABLE IF EXISTS evm_nonce_allocations;
DROP FUNCTION IF EXISTS protect_evm_nonce_allocation();
DROP FUNCTION IF EXISTS allocate_evm_account_nonce();

DROP TRIGGER IF EXISTS evm_account_nonce_states_identity_guard ON evm_account_nonce_states;
DROP TRIGGER IF EXISTS evm_account_nonce_states_network_guard ON evm_account_nonce_states;
DROP TABLE IF EXISTS evm_account_nonce_states;
DROP FUNCTION IF EXISTS protect_evm_nonce_state();
DROP FUNCTION IF EXISTS validate_evm_nonce_state_network();

DROP TRIGGER IF EXISTS withdrawal_reservations_identity_guard ON withdrawal_reservations;
DROP TRIGGER IF EXISTS withdrawal_reservations_insert_guard ON withdrawal_reservations;
DROP TABLE IF EXISTS withdrawal_reservations;
DROP FUNCTION IF EXISTS protect_withdrawal_reservation();
DROP FUNCTION IF EXISTS validate_new_withdrawal_reservation();

DROP TRIGGER IF EXISTS project_asset_accounts_identity_guard ON project_asset_accounts;
DROP TRIGGER IF EXISTS project_asset_postings_append_only ON project_asset_postings;
DROP TRIGGER IF EXISTS project_asset_postings_reference_guard ON project_asset_postings;
DROP TRIGGER IF EXISTS project_asset_postings_account_guard ON project_asset_postings;
DROP TABLE IF EXISTS project_asset_postings;
DROP FUNCTION IF EXISTS reject_project_asset_posting_mutation();
DROP FUNCTION IF EXISTS validate_project_asset_posting_reference();
DROP FUNCTION IF EXISTS lock_project_asset_posting_account();

DROP TABLE IF EXISTS project_asset_accounts;
DROP FUNCTION IF EXISTS protect_project_asset_account();
DROP FUNCTION IF EXISTS validate_outbound_exact_asset_amount(UUID, UUID, NUMERIC, TEXT);

DROP TRIGGER IF EXISTS withdrawals_lease_fence_guard ON withdrawals;
DROP FUNCTION IF EXISTS protect_withdrawal_lease_fence();
DROP INDEX IF EXISTS uq_chain_effects_outbound_identity;
DROP INDEX IF EXISTS uq_withdrawals_outbound_scope;
DROP INDEX IF EXISTS uq_withdrawals_outbound_identity;
ALTER TABLE withdrawals DROP CONSTRAINT IF EXISTS ck_withdrawals_lease_fencing_token;
ALTER TABLE withdrawals DROP COLUMN IF EXISTS lease_fencing_token;

COMMIT;
