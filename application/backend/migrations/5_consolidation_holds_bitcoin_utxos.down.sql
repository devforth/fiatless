BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 5 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of baseline version 5.

DROP TABLE IF EXISTS public.xrpl_sweep_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.xrpl_sweep_account_reserves CASCADE;
DROP TABLE IF EXISTS public.utxos CASCADE;
DROP TABLE IF EXISTS public.tron_sweep_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.sweeps CASCADE;
DROP TABLE IF EXISTS public.sweeping_sessions CASCADE;
DROP TABLE IF EXISTS public.solana_sweep_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_transaction_links CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_signed_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_sessions CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_reconciliation_cases CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_items CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_fee_settlements CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_erc20_plans CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_erc20_balance_observations CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_canonical_reorg_cases CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_canonical_reorg_account_fences CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_broadcast_attempts CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_balance_observations CASCADE;
DROP TABLE IF EXISTS public.bitcoin_utxos CASCADE;
DROP TABLE IF EXISTS public.bitcoin_utxo_reservations CASCADE;
DROP TABLE IF EXISTS public.bitcoin_utxo_ingestion_cursors CASCADE;
DROP TABLE IF EXISTS public.bitcoin_sweep_transaction_links CASCADE;
DROP TABLE IF EXISTS public.bitcoin_sweep_runs CASCADE;
DROP TABLE IF EXISTS public.bitcoin_sweep_intents CASCADE;
DROP TABLE IF EXISTS public.bitcoin_sweep_broadcast_attempts CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_nonce_allocations CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_native_plans CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_leg_executions CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_fee_reservations CASCADE;
DROP TABLE IF EXISTS public.evm_sweep_erc20_plan_legs CASCADE;

COMMIT;
