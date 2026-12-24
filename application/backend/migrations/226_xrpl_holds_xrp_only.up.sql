BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 226 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Locked first, so no token is listed between the check and the drops.
LOCK TABLE public.blockchains, public.chain_assets IN ACCESS EXCLUSIVE MODE;

DO $tokens$
DECLARE
    listed text;
BEGIN
    SELECT string_agg(asset_key, ', ' ORDER BY asset_key) INTO listed
      FROM public.chain_assets WHERE standard = 'xrpl_issued';
    IF listed IS NOT NULL THEN
        RAISE EXCEPTION 'XRPL holds XRP only from this version, and this database lists XRPL tokens: %. Nothing was changed: record the version before this one with fiatless migrate force, and keep the release that lists them', listed
            USING ERRCODE = '55000';
    END IF;
END;
$tokens$;

-- An upgraded database runs its old functions until the definitions are applied, and this trigger would read a dropped
-- table on the next listing; the rest go with it. A new database has none of them yet.
DROP FUNCTION IF EXISTS public.validate_xrpl_issued_asset_issuer() CASCADE;
DROP FUNCTION IF EXISTS public.protect_xrpl_supported_issuer() CASCADE;
DROP FUNCTION IF EXISTS public.protect_xrpl_trust_line() CASCADE;
DROP FUNCTION IF EXISTS public.xrpl_trust_line_refusal(uuid, text, uuid, numeric, text);
DROP FUNCTION IF EXISTS public.xrpl_account_can_fund_trust_line(uuid, text);
DROP TABLE public.xrpl_trust_lines;
DROP TABLE public.xrpl_supported_issuers;

DELETE FROM public.withdrawal_refund_codes WHERE code = 'trust_line_unavailable';

COMMIT;
