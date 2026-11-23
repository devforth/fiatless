BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The Assets page: each asset's network, contract, state and capabilities, without reading chain_assets or the legacy
-- tokens.
CREATE VIEW public.chain_asset_deployments AS
SELECT asset.id AS chain_asset_id, asset.coin_id, asset.blockchain_id, asset.standard, asset.decimals, asset.identity,
       state.state, state.deposit_enabled, state.withdraw_enabled, state.sweep_enabled
  FROM public.chain_assets AS asset
  JOIN public.chain_asset_states AS state
    ON state.chain_asset_id = asset.id AND state.blockchain_id = asset.blockchain_id;

ALTER VIEW public.chain_asset_deployments OWNER TO fiatless_schema_owner;

GRANT SELECT ON TABLE public.chain_asset_deployments TO fiatless_admin;

-- The Prices page: whether each source counts, and the evidence kept when it stopped. The backend stays its only writer.
GRANT SELECT ON TABLE public.market_rate_source_states TO fiatless_admin;

COMMIT;
