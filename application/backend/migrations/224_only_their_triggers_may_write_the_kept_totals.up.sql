BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 224 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- In the order the scanner and the postings take them, so neither deadlocks with this. The history first: a writer waits
-- there, before its triggers run, not inside one that would come back without its right to write the total.
LOCK TABLE public.chain_transactions, public.wallets, public.chain_events, public.chain_effects, public.ledger_postings,
           public.chain_address_balances, public.wallet_movements, public.ledger_account_balances,
           public.treasury_posted_balances IN ACCESS EXCLUSIVE MODE;

-- The four kept totals are written only by their triggers: the api's role may read them, and the trigger functions write
-- them as the schema owner. An upgraded database runs its old functions until the definitions are applied; a new one has
-- none yet.
DO $definer$
DECLARE
    writer regprocedure;
BEGIN
    FOR writer IN
        SELECT proc.oid FROM pg_proc AS proc
         WHERE proc.pronamespace = 'public'::regnamespace
           AND proc.proname IN ('count_changed_chain_address_balances', 'count_deleted_chain_address_balances',
                                'count_inserted_chain_address_balances', 'count_inserted_wallet_movements',
                                'count_moved_chain_address_balance', 'count_movements_of_inserted_wallets',
                                'count_treasury_posted_balances', 'forget_movements_of_deleted_wallets',
                                'post_ledger_account_balances', 'recount_movements_of_changed_network',
                                'recount_movements_of_changed_wallet', 'recount_treasury_of_changed_network',
                                'recount_wallet_movements_of_changed_events',
                                'recount_wallet_movements_of_deleted_effects',
                                'recount_wallet_movements_of_moved_effect', 'uncount_credited_deposit_gap')
    LOOP
        EXECUTE format('ALTER FUNCTION %s SECURITY DEFINER', writer);
    END LOOP;
END;
$definer$;
REVOKE INSERT, UPDATE, DELETE ON public.chain_address_balances, public.ledger_account_balances,
    public.treasury_posted_balances, public.wallet_movements FROM fiatless_runtime;

-- The triggers that refused a direct write go with their functions: the rights refuse it.
DROP FUNCTION IF EXISTS public.reject_direct_chain_address_balance_write() CASCADE;
DROP FUNCTION IF EXISTS public.reject_direct_ledger_account_balance_write() CASCADE;
DROP FUNCTION IF EXISTS public.reject_direct_treasury_posted_balance_write() CASCADE;
DROP FUNCTION IF EXISTS public.reject_direct_kept_row_write() CASCADE;

-- Each wallet's last activity and its assets served only the console's list of wallets, which is gone.
DROP FUNCTION IF EXISTS public.recount_wallet_activity_of_changed_movements() CASCADE;
DROP FUNCTION IF EXISTS public.recount_wallet_activity_of_reverted_transaction() CASCADE;
DROP FUNCTION IF EXISTS public.recount_wallet_activity(uuid[]) CASCADE;
DROP VIEW IF EXISTS public.wallet_assets;
DROP TABLE public.wallet_activity;

COMMIT;
