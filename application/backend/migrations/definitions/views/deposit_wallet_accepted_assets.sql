-- Rule: lists the assets each deposit wallet accepts: every active asset of its network.
-- Mechanism: read only: whatever asks what is credited at a customer's address reads it.
-- Without it: the scanner, the sweeps and the merchant API could each answer another list.
CREATE OR REPLACE VIEW public.deposit_wallet_accepted_assets AS
 SELECT deposit.id AS deposit_wallet_id,
    deposit.blockchain_id,
    asset.id AS chain_asset_id,
    deposit.created_at
   FROM (public.deposit_wallets deposit
     JOIN public.chain_assets asset ON ((asset.blockchain_id = deposit.blockchain_id)))
  WHERE ((asset.state)::text = 'active'::text);

COMMENT ON VIEW public.deposit_wallet_accepted_assets IS
    'Rule: lists the assets each deposit wallet accepts: every active asset of its network. Mechanism: read only: '
    'whatever asks what is credited at a customer''s address reads it. Without it: the scanner, the sweeps and the '
    'merchant API could each answer another list.';

GRANT SELECT ON TABLE public.deposit_wallet_accepted_assets TO fiatless_runtime;
GRANT SELECT ON TABLE public.deposit_wallet_accepted_assets TO fiatless_admin;
