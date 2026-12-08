-- Rule: names each chain asset by its coin's symbol.
-- Mechanism: read only: the console reads it.
-- Without it: the console would show asset ids where operators expect symbols.
CREATE OR REPLACE VIEW public.chain_asset_symbols AS
 SELECT asset.id AS chain_asset_id,
    coin.symbol
   FROM (public.chain_assets asset
     JOIN public.coins coin ON ((coin.id = asset.coin_id)));

COMMENT ON VIEW public.chain_asset_symbols IS
    'Rule: names each chain asset by its coin''s symbol. Mechanism: read only: the console reads it. Without it: '
    'the console would show asset ids where operators expect symbols.';

GRANT SELECT ON TABLE public.chain_asset_symbols TO fiatless_admin;
