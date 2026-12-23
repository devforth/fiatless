BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 217 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- No code of the api deletes from these. With its database password a payout a person approved could be deleted and
-- written again under its id for another address, and the approval's audit row would queue it.
REVOKE DELETE ON public.asset_allowlist_revisions, public.blockchains, public.chain_assets, public.chain_effects,
    public.chain_event_observations, public.chain_events, public.chain_runtime_identities,
    public.chain_signer_bindings, public.chain_sweep_policies, public.chain_sync_checkpoints,
    public.chain_transactions, public.chains, public.coins, public.confirmation_policies,
    public.confirmation_policy_heads, public.deposit_wallet_requested_assets, public.deposit_wallets,
    public.evm_account_nonce_states, public.evm_nonce_allocations, public.history_backfill_job_assets,
    public.history_backfill_jobs, public.ledger_account_balances, public.ledger_accounts,
    public.ledger_chain_transaction_roles, public.ledger_postings, public.outbound_broadcast_attempts,
    public.outbound_canonical_reorg_account_fences, public.outbound_canonical_reorg_cases,
    public.outbound_canonical_reorg_posting_links, public.outbound_reconciliation_cases, public.outbox_events,
    public.wallet_meta, public.wallets, public.withdrawal_reservations, public.withdrawals FROM fiatless_runtime;

COMMIT;
