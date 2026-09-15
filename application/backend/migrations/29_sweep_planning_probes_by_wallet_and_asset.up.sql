BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 29 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 29: the sweep planner asks, per candidate wallet, whether its newest
-- item for the asset was a balance skip and whether the ledger has carried an
-- effect for that wallet and asset since. Both questions are range probes by
-- (wallet, asset, created_at); without these two indexes each one is a scan
-- of the whole table per wallet, per session, per minute.
CREATE INDEX idx_evm_sweep_items_wallet_asset
    ON public.evm_sweep_items (deposit_wallet_id, chain_asset_id, created_at);

CREATE INDEX idx_chain_effects_wallet_asset_created
    ON public.chain_effects (wallet_id, chain_asset_id, created_at)
    WHERE wallet_id IS NOT NULL;

COMMIT;
