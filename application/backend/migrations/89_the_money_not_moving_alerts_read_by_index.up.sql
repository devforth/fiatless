BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The metrics scrape reads these ranges for the money-not-moving gauges; without them each reads a whole table.
CREATE INDEX idx_withdrawals_open
    ON public.withdrawals (blockchain_id, created_at)
    WHERE status IN ('queued', 'signing', 'broadcast', 'confirming');

CREATE INDEX idx_withdrawals_completed
    ON public.withdrawals (blockchain_id, completed_at)
    WHERE completed_at IS NOT NULL;

CREATE INDEX idx_chain_transactions_confirmed
    ON public.chain_transactions (blockchain_id, confirmed_at)
    WHERE state = 'confirmed';

CREATE INDEX idx_evm_sweep_items_settled
    ON public.evm_sweep_items (blockchain_id, updated_at)
    WHERE status = 'settled';

-- The newest sweep verdict per wallet and asset is one probe however often the planner re-enrols the wallet.
CREATE INDEX idx_evm_sweep_items_verdicts
    ON public.evm_sweep_items (deposit_wallet_id, chain_asset_id, created_at)
    WHERE status = 'settled' OR skip_reason_code IN ('zero_balance', 'below_threshold');

CREATE INDEX idx_history_backfill_jobs_completed
    ON public.history_backfill_jobs (blockchain_id, completed_at)
    WHERE status = 'completed';

CREATE INDEX idx_deposit_wallets_owed
    ON public.deposit_wallets (blockchain_id, created_at)
    WHERE status IN ('queued', 'allocating');

CREATE INDEX idx_deposit_wallets_activated
    ON public.deposit_wallets (blockchain_id, completed_at)
    WHERE status = 'active';

CREATE INDEX idx_chain_effects_deposit_credits
    ON public.chain_effects (created_at)
    WHERE wallet_id IS NOT NULL AND kind = 'balance_delta' AND amount > 0;

COMMIT;
