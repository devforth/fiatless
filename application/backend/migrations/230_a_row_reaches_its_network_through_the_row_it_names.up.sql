BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 230 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Locked before anything changes, first in the order of a block write. No one order suits every transaction of the
-- running api (a payout's starts from withdrawals): a deadlock with one drops these locks, and they are taken again.
DO $locks$
BEGIN
    LOOP
        BEGIN
            LOCK TABLE public.chain_sync_checkpoints, public.blockchains, public.chain_assets,
                public.confirmation_policy_heads, public.confirmation_policies, public.chain_transactions,
                public.chain_events, public.chain_effects, public.evm_nonce_allocations,
                public.outbound_reconciliation_cases, public.chain_sweep_switches, public.deposit_wallets,
                public.bitcoin_sweep_broadcast_attempts, public.evm_account_nonce_states,
                public.chain_sweep_policies, public.ledger_accounts, public.withdrawal_reservations,
                public.webhook_deliveries, public.webhook_endpoints, public.treasury_custody, public.outbox_events,
                public.task_health, public.treasury_funding_gates, public.outbound_broadcast_attempts,
                public.withdrawals, public.bitcoin_sweep_runs, public.treasury_incidents,
                public.treasury_transfer_refusals, public.bitcoin_transaction_intents,
                public.treasury_payout_headroom, public.evm_nonce_consumption_proofs,
                public.evm_nonce_proof_retirements, public.bitcoin_sweep_transaction_links, public.coins,
                public.treasury_funding_refusals, public.treasury_counts, public.history_backfill_jobs
                IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN deadlock_detected THEN
            NULL;
        END;
    END LOOP;
END;
$locks$;

-- Each of these tables names a row of the same network by another key, its columns NOT NULL and blockchain_id one of
-- them, in a table that itself leads to blockchains: that key refuses a row of an unknown network.
ALTER TABLE public.bitcoin_sweep_runs DROP CONSTRAINT fk_bitcoin_sweep_runs_blockchain;
ALTER TABLE public.bitcoin_sweep_transaction_links DROP CONSTRAINT fk_bitcoin_sweep_transaction_links_blockchain;
ALTER TABLE public.bitcoin_transaction_intents DROP CONSTRAINT fk_bitcoin_transaction_intents_blockchain;
ALTER TABLE public.chain_assets DROP CONSTRAINT fk_chain_assets_blockchain;
ALTER TABLE public.chain_effects DROP CONSTRAINT fk_chain_effects_blockchain;
ALTER TABLE public.chain_events DROP CONSTRAINT fk_chain_events_blockchain;
ALTER TABLE public.chain_sync_checkpoints DROP CONSTRAINT fk_chain_sync_checkpoints_blockchain;
ALTER TABLE public.chain_transactions DROP CONSTRAINT fk_chain_transactions_blockchain;
ALTER TABLE public.confirmation_policy_heads DROP CONSTRAINT fk_confirmation_policy_heads_blockchain;
ALTER TABLE public.evm_nonce_consumption_proofs DROP CONSTRAINT fk_evm_nonce_consumption_proofs_blockchain;
ALTER TABLE public.evm_nonce_proof_retirements DROP CONSTRAINT fk_evm_nonce_proof_retirements_blockchain;
ALTER TABLE public.history_backfill_jobs DROP CONSTRAINT fk_history_backfill_jobs_blockchain;
ALTER TABLE public.ledger_accounts DROP CONSTRAINT fk_ledger_accounts_blockchain;
ALTER TABLE public.outbound_reconciliation_cases DROP CONSTRAINT fk_outbound_reconciliation_cases_blockchain;
ALTER TABLE public.treasury_counts DROP CONSTRAINT fk_treasury_counts_blockchain;
ALTER TABLE public.treasury_custody DROP CONSTRAINT fk_treasury_custody_blockchain;
ALTER TABLE public.treasury_funding_gates DROP CONSTRAINT fk_treasury_funding_gates_blockchain;
ALTER TABLE public.treasury_funding_refusals DROP CONSTRAINT fk_treasury_funding_refusals_blockchain;
ALTER TABLE public.treasury_incidents DROP CONSTRAINT fk_treasury_incidents_blockchain;
ALTER TABLE public.treasury_payout_headroom DROP CONSTRAINT fk_treasury_payout_headroom_blockchain;
ALTER TABLE public.treasury_transfer_refusals DROP CONSTRAINT fk_treasury_transfer_refusals_blockchain;
ALTER TABLE public.withdrawals DROP CONSTRAINT fk_withdrawals_blockchain;

-- No query is served by these: a condition the table's CHECK never lets a row meet, a repeat of another index, or a
-- lookup nothing makes. A coin's code stays unique in any case by uq_coins_lower_code.
DROP INDEX public.idx_deposit_wallets_owed;
DROP INDEX public.idx_chain_transactions_stale_scanner;
DROP INDEX public.idx_chain_transactions_policy;
DROP INDEX public.idx_confirmation_policy_heads_policy;
DROP INDEX public.idx_webhook_endpoints_active;
DROP INDEX public.idx_task_health_stale;
DROP INDEX public.uq_chain_sync_checkpoints_id_blockchain;
ALTER TABLE public.coins DROP CONSTRAINT coins_code_key;

-- Each said only that a time is not before the row's created_at or started_at. None guards a balance, a nonce or a
-- state, and a clock behind the database's could fail a payment's write by one.
ALTER TABLE public.bitcoin_sweep_broadcast_attempts
    DROP CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_completed,
    DROP CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_updated;
ALTER TABLE public.bitcoin_sweep_runs DROP CONSTRAINT ck_bitcoin_sweep_runs_updated;
ALTER TABLE public.chain_assets DROP CONSTRAINT ck_chain_assets_updated_not_before_created;
ALTER TABLE public.chain_sweep_policies DROP CONSTRAINT ck_chain_sweep_policies_updated_not_before_created;
ALTER TABLE public.chain_sweep_switches DROP CONSTRAINT ck_chain_sweep_switches_times;
ALTER TABLE public.chain_transactions
    DROP CONSTRAINT ck_chain_transactions_calculated_not_before_created,
    DROP CONSTRAINT ck_chain_transactions_confirmed_not_before_created,
    DROP CONSTRAINT ck_chain_transactions_reverted_not_before_created,
    DROP CONSTRAINT ck_chain_transactions_updated_not_before_created;
ALTER TABLE public.confirmation_policies DROP CONSTRAINT ck_confirmation_policies_activated_not_before_created;
ALTER TABLE public.deposit_wallets
    DROP CONSTRAINT ck_deposit_wallets_history_sync_completed_not_before_created,
    DROP CONSTRAINT ck_deposit_wallets_updated_not_before_created;
ALTER TABLE public.evm_account_nonce_states DROP CONSTRAINT ck_evm_account_nonce_states_updated_not_before_created;
ALTER TABLE public.evm_nonce_allocations
    DROP CONSTRAINT ck_evm_nonce_allocations_signed_not_before_created,
    DROP CONSTRAINT ck_evm_nonce_allocations_updated_not_before_created;
ALTER TABLE public.history_backfill_jobs
    DROP CONSTRAINT ck_history_backfill_jobs_completed_not_before_created,
    DROP CONSTRAINT ck_history_backfill_jobs_last_error_not_before_created;
ALTER TABLE public.ledger_accounts DROP CONSTRAINT ck_ledger_accounts_updated_not_before_created;
ALTER TABLE public.outbound_broadcast_attempts
    DROP CONSTRAINT ck_outbound_broadcast_attempts_completed_not_before_started,
    DROP CONSTRAINT ck_outbound_broadcast_attempts_updated_not_before_created;
ALTER TABLE public.outbound_reconciliation_cases
    DROP CONSTRAINT ck_outbound_reconciliation_cases_attempt_not_before_created,
    DROP CONSTRAINT ck_outbound_reconciliation_cases_attention_not_before_created,
    DROP CONSTRAINT ck_outbound_reconciliation_cases_last_error_not_before_created,
    DROP CONSTRAINT ck_outbound_reconciliation_cases_resolved_not_before_created,
    DROP CONSTRAINT ck_outbound_reconciliation_cases_updated_not_before_created;
ALTER TABLE public.outbox_events DROP CONSTRAINT ck_outbox_events_published;
ALTER TABLE public.webhook_deliveries DROP CONSTRAINT ck_webhook_deliveries_updated;
ALTER TABLE public.webhook_endpoints DROP CONSTRAINT ck_webhook_endpoints_updated;
ALTER TABLE public.withdrawal_reservations
    DROP CONSTRAINT ck_withdrawal_reservations_terminal_not_before_created,
    DROP CONSTRAINT ck_withdrawal_reservations_updated_not_before_created;
ALTER TABLE public.withdrawals
    DROP CONSTRAINT ck_withdrawals_broadcast_not_before_created,
    DROP CONSTRAINT ck_withdrawals_completed_not_before_created,
    DROP CONSTRAINT ck_withdrawals_last_attempt_not_before_created,
    DROP CONSTRAINT ck_withdrawals_last_error_not_before_created,
    DROP CONSTRAINT ck_withdrawals_updated_not_before_created;

COMMIT;
