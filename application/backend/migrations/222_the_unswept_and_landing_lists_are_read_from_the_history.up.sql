BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 222 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The deposit gauge and the custody evaluation read the history by key, so the three lists kept for them go, first
-- their functions (each with its triggers), then the tables with their own.
DROP FUNCTION IF EXISTS public.forget_deleted_deposit_credits() CASCADE;
DROP FUNCTION IF EXISTS public.owe_changed_deposit_credits() CASCADE;
DROP FUNCTION IF EXISTS public.owe_credits_of_changed_deposit_wallet() CASCADE;
DROP FUNCTION IF EXISTS public.owe_credits_of_changed_events() CASCADE;
DROP FUNCTION IF EXISTS public.owe_credits_of_changed_sweep_policy() CASCADE;
DROP FUNCTION IF EXISTS public.owe_credits_of_changed_transaction() CASCADE;
DROP FUNCTION IF EXISTS public.owe_inserted_deposit_credits() CASCADE;
DROP FUNCTION IF EXISTS public.settle_credits_of_changed_sweep() CASCADE;
DROP FUNCTION IF EXISTS public.settle_credits_of_changed_sweep_verdict() CASCADE;
DROP FUNCTION IF EXISTS public.refresh_unswept_deposit_credits(uuid[]) CASCADE;
DROP FUNCTION IF EXISTS public.refresh_unswept_deposit_pair(uuid, uuid) CASCADE;
DROP FUNCTION IF EXISTS public.reject_direct_unswept_deposit_credit_write() CASCADE;
DROP FUNCTION IF EXISTS public.forget_landings_of_deleted_transactions() CASCADE;
DROP FUNCTION IF EXISTS public.queue_landings_of_bitcoin_sweep_intents() CASCADE;
DROP FUNCTION IF EXISTS public.queue_landings_of_inserted_transactions() CASCADE;
DROP FUNCTION IF EXISTS public.queue_landings_of_payout_intents() CASCADE;
DROP FUNCTION IF EXISTS public.requeue_landings_of_changed_transaction() CASCADE;
DROP FUNCTION IF EXISTS public.settle_landings_of_links() CASCADE;
DROP FUNCTION IF EXISTS public.settle_landings_of_postings() CASCADE;
DROP FUNCTION IF EXISTS public.settle_landings_of_roles() CASCADE;
DROP FUNCTION IF EXISTS public.refresh_landings(uuid[]) CASCADE;
DROP TABLE public.unswept_deposit_credits;
DROP TABLE public.unsettled_payout_landings;
DROP TABLE public.unlinked_sweep_landings;

-- The evaluation reads a network's failed withdrawals on every run: what one signed can land long after it failed.
CREATE INDEX idx_withdrawals_failed ON public.withdrawals (blockchain_id) WHERE status = 'failed';

-- No query orders the roles by their time: every reader finds them by transaction.
DROP INDEX public.idx_ledger_chain_transaction_roles_listing;

COMMIT;
