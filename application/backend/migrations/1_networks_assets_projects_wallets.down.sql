BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 1 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of baseline version 1.

DROP TABLE IF EXISTS public.wallets CASCADE;
DROP TABLE IF EXISTS public.wallet_meta CASCADE;
DROP TABLE IF EXISTS public.tokens CASCADE;
DROP TABLE IF EXISTS public.projects CASCADE;
DROP TABLE IF EXISTS public.deposit_wallets CASCADE;
DROP TABLE IF EXISTS public.deposit_wallet_requested_assets CASCADE;
DROP TABLE IF EXISTS public.confirmation_policy_heads CASCADE;
DROP TABLE IF EXISTS public.confirmation_policies CASCADE;
DROP TABLE IF EXISTS public.coins CASCADE;
DROP TABLE IF EXISTS public.chains CASCADE;
DROP TABLE IF EXISTS public.chain_assets CASCADE;
DROP TABLE IF EXISTS public.chain_asset_states CASCADE;
DROP TABLE IF EXISTS public.blockchains CASCADE;
DROP TABLE IF EXISTS public.asset_allowlist_revisions CASCADE;
DROP TABLE IF EXISTS public.chain_signer_bindings CASCADE;
DROP TABLE IF EXISTS public.chain_runtime_identities CASCADE;

COMMIT;
