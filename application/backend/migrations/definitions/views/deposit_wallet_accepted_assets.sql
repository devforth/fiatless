-- Rule: lists the assets each deposit wallet accepts: those it requested, or, when it accepts all, every active
--   deposit asset of its network.
-- Mechanism: read only: the deposit checks, the console and the merchant API read it.
-- Without it: a deposit in an asset the customer never requested could be credited, or one they did refused.
CREATE OR REPLACE VIEW public.deposit_wallet_accepted_assets AS
 SELECT requested.deposit_wallet_id,
    requested.blockchain_id,
    requested.chain_asset_id,
    requested.created_at
   FROM public.deposit_wallet_requested_assets requested
UNION ALL
 SELECT deposit.id AS deposit_wallet_id,
    deposit.blockchain_id,
    asset.id AS chain_asset_id,
    deposit.created_at
   FROM (public.deposit_wallets deposit
     JOIN public.chain_assets asset ON ((asset.blockchain_id = deposit.blockchain_id)))
  WHERE (deposit.accepts_all_assets AND ((asset.state)::text = 'active'::text) AND (asset.deposit_enabled OR (EXISTS ( SELECT 1
           FROM public.chain_effects received
          WHERE ((received.wallet_id = deposit.wallet_id) AND (received.chain_asset_id = asset.id))
         OFFSET 0))) AND (NOT (EXISTS ( SELECT 1
           FROM public.deposit_wallet_requested_assets requested
          WHERE ((requested.deposit_wallet_id = deposit.id) AND (requested.chain_asset_id = asset.id))))));

COMMENT ON VIEW public.deposit_wallet_accepted_assets IS
    'Rule: lists the assets each deposit wallet accepts: those it requested, or, when it accepts all, every active '
    'deposit asset of its network. Mechanism: read only: the deposit checks, the console and the merchant API read '
    'it. Without it: a deposit in an asset the customer never requested could be credited, or one they did refused.';

GRANT SELECT ON TABLE public.deposit_wallet_accepted_assets TO fiatless_runtime;
GRANT SELECT ON TABLE public.deposit_wallet_accepted_assets TO fiatless_admin;
