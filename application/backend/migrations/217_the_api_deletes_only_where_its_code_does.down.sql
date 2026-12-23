BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 217 rollback must run as fiatless_schema_owner, got %', current_user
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

GRANT DELETE ON public.asset_allowlist_revisions, public.blockchains, public.chain_assets, public.chain_effects,
    public.chain_event_observations, public.chain_events, public.chain_runtime_identities,
    public.chain_signer_bindings, public.chain_sweep_policies, public.chain_sync_checkpoints,
    public.chain_transactions, public.chains, public.coins, public.confirmation_policies,
    public.confirmation_policy_heads, public.deposit_wallet_requested_assets, public.deposit_wallets,
    public.evm_account_nonce_states, public.evm_nonce_allocations, public.history_backfill_job_assets,
    public.history_backfill_jobs, public.ledger_account_balances, public.ledger_accounts,
    public.ledger_chain_transaction_roles, public.ledger_postings, public.outbound_broadcast_attempts,
    public.outbound_canonical_reorg_account_fences, public.outbound_canonical_reorg_cases,
    public.outbound_canonical_reorg_posting_links, public.outbound_reconciliation_cases, public.outbox_events,
    public.wallet_meta, public.wallets, public.withdrawal_reservations, public.withdrawals TO fiatless_runtime;

COMMIT;
