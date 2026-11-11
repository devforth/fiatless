BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: the payout gates sum each account's postings again; the balances, their triggers and the indexes go.
-- The lock and the evidence guard are the previous head's.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;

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
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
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

DROP INDEX public.idx_bitcoin_utxos_address;
CREATE INDEX idx_bitcoin_utxos_address ON public.bitcoin_utxos USING btree (blockchain_id, address, status);
DROP INDEX public.idx_chain_events_position;
DROP INDEX public.idx_project_asset_postings_treasury_roots;
DROP TRIGGER project_asset_account_balances_follow_postings ON public.project_asset_account_balances;
DROP TRIGGER project_asset_postings_balance ON public.project_asset_postings;
DROP FUNCTION public.reject_direct_project_asset_account_balance_write();
DROP FUNCTION public.post_project_asset_account_balances();
DROP TABLE public.project_asset_account_balances;

COMMIT;
