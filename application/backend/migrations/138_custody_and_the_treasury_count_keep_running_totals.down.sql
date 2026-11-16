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

-- Rollback: custody readings, the treasury page and the custody evaluation sum the history again; the totals go.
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

DROP TRIGGER unswept_deposit_credits_follow_credits ON public.unswept_deposit_credits;
DROP TRIGGER chain_sweep_policies_owe_moved_deposit_credits ON public.chain_sweep_policies;
DROP TRIGGER chain_sweep_policies_owe_deposit_credits ON public.chain_sweep_policies;
DROP TRIGGER evm_sweep_leg_executions_settle_changed_deposit_credits ON public.evm_sweep_leg_executions;
DROP TRIGGER evm_sweep_leg_executions_settle_deposit_credits ON public.evm_sweep_leg_executions;
DROP TRIGGER evm_sweep_items_settle_changed_deposit_credits ON public.evm_sweep_items;
DROP TRIGGER evm_sweep_items_settle_deposit_credits ON public.evm_sweep_items;
DROP TRIGGER deposit_wallets_owe_relinked_deposit_credits ON public.deposit_wallets;
DROP TRIGGER deposit_wallets_owe_deposit_credits ON public.deposit_wallets;
DROP TRIGGER chain_transactions_owe_deposit_credits ON public.chain_transactions;
DROP TRIGGER chain_events_owe_deposit_credits ON public.chain_events;
DROP TRIGGER chain_effects_forget_deposit_credits ON public.chain_effects;
DROP TRIGGER chain_effects_owe_changed_deposit_credits ON public.chain_effects;
DROP TRIGGER chain_effects_owe_deposit_credits ON public.chain_effects;
DROP FUNCTION public.reject_direct_unswept_deposit_credit_write();
DROP FUNCTION public.owe_credits_of_changed_sweep_policy();
DROP FUNCTION public.settle_credits_of_changed_sweep_leg();
DROP FUNCTION public.settle_credits_of_changed_sweep_item();
DROP FUNCTION public.owe_credits_of_changed_deposit_wallet();
DROP FUNCTION public.owe_credits_of_changed_transaction();
DROP FUNCTION public.owe_credits_of_changed_events();
DROP FUNCTION public.forget_deleted_deposit_credits();
DROP FUNCTION public.owe_changed_deposit_credits();
DROP FUNCTION public.owe_inserted_deposit_credits();
DROP FUNCTION public.refresh_unswept_deposit_pair(uuid, uuid);
DROP FUNCTION public.refresh_unswept_deposit_credits(uuid[]);
DROP FUNCTION public.sweep_item_handles_credits(uuid);
DROP TABLE public.unswept_deposit_credits;
DROP TRIGGER treasury_posted_balances_follow_postings ON public.treasury_posted_balances;
DROP TRIGGER chain_runtime_identities_recount_moved_treasury ON public.chain_runtime_identities;
DROP TRIGGER chain_runtime_identities_recount_treasury ON public.chain_runtime_identities;
DROP TRIGGER wallet_meta_recount_moved_treasury ON public.wallet_meta;
DROP TRIGGER wallet_meta_recount_treasury ON public.wallet_meta;
DROP TRIGGER deposit_gap_incidents_uncount_treasury ON public.deposit_gap_incidents;
DROP TRIGGER project_asset_postings_treasury_balance ON public.project_asset_postings;
DROP FUNCTION public.reject_direct_treasury_posted_balance_write();
DROP FUNCTION public.recount_treasury_of_changed_network();
DROP FUNCTION public.recount_treasury_posted_balances(uuid);
DROP FUNCTION public.uncount_credited_deposit_gap();
DROP FUNCTION public.count_treasury_posted_balances();
DROP FUNCTION public.treasury_posted_sums(uuid);
DROP FUNCTION public.posting_root(uuid);
DROP FUNCTION public.treasury_takes_root(text, uuid);
DROP TABLE public.treasury_posted_balances;
DROP TRIGGER chain_address_balances_follow_effects ON public.chain_address_balances;
DROP TRIGGER chain_events_count_address_balances ON public.chain_events;
DROP TRIGGER chain_effects_move_address_balance ON public.chain_effects;
DROP TRIGGER chain_effects_uncount_address_balances ON public.chain_effects;
DROP TRIGGER chain_effects_count_address_balances ON public.chain_effects;
DROP FUNCTION public.reject_direct_chain_address_balance_write();
DROP FUNCTION public.count_changed_chain_address_balances();
DROP FUNCTION public.count_moved_chain_address_balance();
DROP FUNCTION public.count_deleted_chain_address_balances();
DROP FUNCTION public.count_inserted_chain_address_balances();
DROP TABLE public.chain_address_balances;

COMMIT;
