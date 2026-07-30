BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 2 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of baseline version 2.

DROP TABLE IF EXISTS public.wallet_sync_cursors CASCADE;
DROP TABLE IF EXISTS public.transactions CASCADE;
DROP TABLE IF EXISTS public.project_chain_transactions CASCADE;
DROP TABLE IF EXISTS public.project_chain_transaction_roles CASCADE;
DROP TABLE IF EXISTS public.history_backfill_jobs CASCADE;
DROP TABLE IF EXISTS public.history_backfill_job_assets CASCADE;
DROP TABLE IF EXISTS public.chain_transactions CASCADE;
DROP TABLE IF EXISTS public.chain_sync_checkpoints CASCADE;
DROP TABLE IF EXISTS public.chain_ingest_conflicts CASCADE;
DROP TABLE IF EXISTS public.chain_events CASCADE;
DROP TABLE IF EXISTS public.chain_event_observations CASCADE;
DROP TABLE IF EXISTS public.chain_effects CASCADE;
DROP TABLE IF EXISTS public.chain_blocks CASCADE;
DROP TABLE IF EXISTS public.blockchain_parses CASCADE;

COMMIT;
