BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 3 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of baseline version 3.

DROP TABLE IF EXISTS public.project_asset_postings CASCADE;
DROP TABLE IF EXISTS public.project_asset_accounts CASCADE;
DROP TABLE IF EXISTS public.outbox_events CASCADE;
DROP TABLE IF EXISTS public.outbound_canonical_reorg_posting_links CASCADE;
DROP TABLE IF EXISTS public.outbound_canonical_reorg_cases CASCADE;
DROP TABLE IF EXISTS public.outbound_canonical_reorg_account_fences CASCADE;

COMMIT;
