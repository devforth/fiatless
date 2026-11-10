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

-- Rollback: the late claims read the network's history again; the queues and their triggers go.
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

DROP TRIGGER treasury_funding_gates_queue_late_work ON public.treasury_funding_gates;
DROP TRIGGER project_asset_postings_queue_late_work ON public.project_asset_postings;
DROP TRIGGER bitcoin_sweep_transaction_links_queue_late_work ON public.bitcoin_sweep_transaction_links;
DROP TRIGGER evm_sweep_transaction_links_queue_late_work ON public.evm_sweep_transaction_links;
DROP TRIGGER project_chain_transactions_queue_late_work ON public.project_chain_transactions;
DROP TRIGGER chain_effects_queue_late_work ON public.chain_effects;
DROP TRIGGER chain_events_queue_late_work_update ON public.chain_events;
DROP TRIGGER chain_events_queue_late_work_insert ON public.chain_events;
DROP FUNCTION public.queue_late_work_of_postings();
DROP FUNCTION public.queue_late_work_of_gate();
DROP FUNCTION public.queue_late_work_of_effects();
DROP FUNCTION public.queue_late_work_of_transactions();
DROP TABLE public.late_work_addresses;
DROP TABLE public.late_work_transactions;

COMMIT;
