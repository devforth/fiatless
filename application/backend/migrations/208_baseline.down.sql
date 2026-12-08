BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 208 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Refuses while public holds anything but the seeded role, configuration and the runner's bookkeeping.
DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname NOT IN ('schema_migrations', 'schema_definitions')
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSIF relation IN ('payout_approval_settings', 'node_read_modes', 'withdrawal_refund_codes') THEN
            -- Configuration, not evidence.
            occupied := FALSE;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

-- CASCADE takes the views and triggers on these tables; fiatless migrate drops the functions after this file.
DROP TABLE
    public.admin_console_sessions,
    public.admin_roles,
    public.admin_users,
    public.agent_sessions,
    public.agent_turns,
    public.asset_allowlist_revisions,
    public.audit_events,
    public.bitcoin_sweep_broadcast_attempts,
    public.bitcoin_sweep_intents,
    public.bitcoin_sweep_runs,
    public.bitcoin_sweep_transaction_links,
    public.bitcoin_transaction_intents,
    public.bitcoin_utxo_ingestion_cursors,
    public.bitcoin_utxo_reservations,
    public.bitcoin_utxos,
    public.blockchains,
    public.chain_address_balances,
    public.chain_assets,
    public.chain_blocks,
    public.chain_effects,
    public.chain_event_observations,
    public.chain_events,
    public.chain_ingest_conflicts,
    public.chain_runtime_identities,
    public.chain_signer_binding_revisions,
    public.chain_signer_bindings,
    public.chain_sweep_policies,
    public.chain_sweep_switches,
    public.chain_sync_checkpoints,
    public.chain_transactions,
    public.chains,
    public.coins,
    public.confirmation_policies,
    public.confirmation_policy_heads,
    public.database_identities,
    public.deposit_balance_read_failures,
    public.deposit_balance_readings,
    public.deposit_gap_incidents,
    public.deposit_wallet_requested_assets,
    public.deposit_wallets,
    public.evm_account_nonce_states,
    public.evm_fee_policies,
    public.evm_nonce_allocations,
    public.evm_nonce_consumption_proofs,
    public.evm_nonce_gap_fills,
    public.evm_nonce_proof_retirements,
    public.evm_treasury_nonce_drifts,
    public.history_backfill_job_assets,
    public.history_backfill_jobs,
    public.idempotency_keys,
    public.lane_item_quarantine,
    public.late_work_addresses,
    public.late_work_transactions,
    public.market_rate_observations,
    public.market_rate_provider_polls,
    public.market_rate_source_states,
    public.node_read_modes,
    public.outbound_broadcast_attempts,
    public.outbound_canonical_reorg_account_fences,
    public.outbound_canonical_reorg_cases,
    public.outbound_canonical_reorg_posting_links,
    public.outbound_fee_limit_holds,
    public.outbound_reconciliation_cases,
    public.outbox_events,
    public.own_spend_verdicts,
    public.payout_approval_settings,
    public.payout_send_holds,
    public.ledger_account_balances,
    public.ledger_accounts,
    public.ledger_postings,
    public.ledger_chain_transaction_roles,
    public.recovery_holds,
    public.recovery_index_floors,
    public.recovery_send_readings,
    public.recovery_outflow_decisions,
    public.repeated_payout_releases,
    public.retired_payout_references,
    public.signed_transaction_intents,
    public.sweep_verdicts,
    public.task_health,
    public.transaction_usd_rates,
    public.treasury_counts,
    public.treasury_custody,
    public.treasury_freshness,
    public.treasury_funding_gates,
    public.treasury_funding_refusals,
    public.treasury_incidents,
    public.treasury_posted_balances,
    public.treasury_transfer_refusals,
    public.unlinked_sweep_landings,
    public.unrequested_arrival_dismissals,
    public.unrequested_arrival_incidents,
    public.unrequested_arrival_payments,
    public.unsettled_payout_landings,
    public.unswept_deposit_credits,
    public.wallet_meta,
    public.wallet_movements,
    public.wallets,
    public.webhook_deliveries,
    public.webhook_delivery_totals,
    public.webhook_endpoints,
    public.webhook_private_addresses,
    public.withdrawal_refund_codes,
    public.withdrawal_reservations,
    public.withdrawal_settlement_rulings,
    public.withdrawals,
    public.xrpl_account_reserves,
    public.xrpl_supported_issuers,
    public.xrpl_trust_lines
    CASCADE;

REVOKE SELECT ON TABLE public.schema_migrations FROM fiatless_runtime;
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner GRANT ALL ON FUNCTIONS TO PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner GRANT ALL ON TYPES TO PUBLIC;
REVOKE USAGE ON SCHEMA public FROM fiatless_runtime, fiatless_admin;
GRANT USAGE ON SCHEMA public TO PUBLIC;

COMMIT;
