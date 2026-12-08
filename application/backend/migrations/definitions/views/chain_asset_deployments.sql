-- Rule: lists each chain asset with its deposit and payout switches and whether a sweep policy is on.
-- Mechanism: read only: the console's asset pages read it.
-- Without it: the console would show an asset's switches from three places that can disagree.
CREATE OR REPLACE VIEW public.chain_asset_deployments AS
 SELECT id AS chain_asset_id,
    coin_id,
    blockchain_id,
    standard,
    decimals,
    identity,
    state,
    deposit_enabled,
    withdraw_enabled,
    (EXISTS ( SELECT 1
           FROM public.chain_sweep_policies policy
          WHERE ((policy.chain_asset_id = asset.id) AND (policy.blockchain_id = asset.blockchain_id) AND policy.enabled))) AS sweep_enabled
   FROM public.chain_assets asset;

COMMENT ON VIEW public.chain_asset_deployments IS
    'Rule: lists each chain asset with its deposit and payout switches and whether a sweep policy is on. Mechanism:'
    ' read only: the console''s asset pages read it. Without it: the console would show an asset''s switches from '
    'three places that can disagree.';

GRANT SELECT ON TABLE public.chain_asset_deployments TO fiatless_admin;
