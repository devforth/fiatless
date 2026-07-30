BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 4 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of baseline version 4.

DROP TABLE IF EXISTS public.xrpl_trust_lines CASCADE;
DROP TABLE IF EXISTS public.xrpl_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.xrpl_supported_issuers CASCADE;
DROP TABLE IF EXISTS public.xrpl_account_reserves CASCADE;
DROP TABLE IF EXISTS public.tron_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.solana_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.signed_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.outbound_reconciliation_cases CASCADE;
DROP TABLE IF EXISTS public.outbound_broadcast_attempts CASCADE;
DROP TABLE IF EXISTS public.evm_account_nonce_states CASCADE;
DROP TABLE IF EXISTS public.bitcoin_transaction_intents CASCADE;
DROP TABLE IF EXISTS public.withdrawal_reservations CASCADE;
DROP TABLE IF EXISTS public.withdrawals CASCADE;
DROP TABLE IF EXISTS public.evm_nonce_allocations CASCADE;

COMMIT;
