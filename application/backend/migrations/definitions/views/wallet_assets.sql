-- Rule: lists each asset a wallet holds a balance row of, as wallet_asset_balances does: every asset it moved, and every
--   asset a credited deposit gap counts for it on its network.
-- Mechanism: read only: the console's Wallets list searches by asset through it, a wallet's movements by their key.
-- Without it: a search by asset would sum every wallet's balances to find the ones that hold it.
CREATE OR REPLACE VIEW public.wallet_assets AS
SELECT movement.wallet_id, movement.chain_asset_id, false AS credited
  FROM public.wallet_movements AS movement
UNION ALL
SELECT wallet.id, gap.chain_asset_id, true
  FROM public.deposit_gap_incidents AS gap
  JOIN public.deposit_wallets AS credited ON credited.id = gap.deposit_wallet_id
  JOIN public.wallets AS wallet ON wallet.id = credited.wallet_id
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = gap.chain_asset_id AND asset.blockchain_id = meta.blockchain_id
 WHERE gap.status = 'credited';

COMMENT ON VIEW public.wallet_assets IS
    'Rule: lists each asset a wallet holds a balance row of, as wallet_asset_balances does: every asset it moved, and '
    'every asset a credited deposit gap counts for it on its network. Mechanism: read only: the console''s Wallets '
    'list searches by asset through it, a wallet''s movements by their key. Without it: a search by asset would sum '
    'every wallet''s balances to find the ones that hold it.';

GRANT SELECT ON TABLE public.wallet_assets TO fiatless_admin;
