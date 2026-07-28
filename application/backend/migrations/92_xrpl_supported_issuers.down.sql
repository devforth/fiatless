-- Migration 92 rollback — the XRPL issuer policy is forgotten.
--
-- It REFUSES while any xrpl_issued asset exists. chain_assets rows are immutable
-- and undeletable, so dropping the policy out from under one would leave an
-- admitted, decodable asset whose issuer nothing on this deployment ever
-- approved — and no later check could tell it apart from one that was approved,
-- because the evidence would be gone.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 92 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

DO $migration92_down_guard$
DECLARE
    live BIGINT;
BEGIN
    SELECT count(*) INTO live
      FROM public.chain_assets
     WHERE standard = 'xrpl_issued';
    IF live > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 92: % XRPL issued asset(s) are admitted against this policy', live
            USING ERRCODE = '55000';
    END IF;
END;
$migration92_down_guard$;

DROP TRIGGER IF EXISTS chain_assets_xrpl_issuer_is_approved ON public.chain_assets;
DROP FUNCTION IF EXISTS public.validate_xrpl_issued_asset_issuer();

DROP TRIGGER IF EXISTS xrpl_supported_issuers_protected ON public.xrpl_supported_issuers;
DROP FUNCTION IF EXISTS public.protect_xrpl_supported_issuer();

DROP TABLE IF EXISTS public.xrpl_supported_issuers;

COMMIT;
