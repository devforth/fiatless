-- Rule: lists each deposit gap incident with its customer, asset, balances and state.
-- Mechanism: read only: the console reads it.
-- Without it: the console would show gaps without the customer and asset an operator decides by.
CREATE OR REPLACE VIEW public.deposit_gaps AS
 SELECT gap.id,
    gap.blockchain_id,
    gap.deposit_wallet_id,
    deposit.external_id AS customer,
    gap.chain_asset_id,
    (coin.symbol)::text AS symbol,
    asset.decimals,
    gap.kind,
    gap.status,
    gap."position",
    gap.block_hash,
    gap.chain_balance,
    gap.ledger_balance,
    gap.delta,
    gap.detected_at,
    gap.last_seen_at,
    gap.closed_at,
    gap.credited_by,
    gap.credit_reason,
    gap.credit_tx_hash,
    gap.posting_id,
    gap.audit_event_id
   FROM (((public.deposit_gap_incidents gap
     JOIN public.deposit_wallets deposit ON ((deposit.id = gap.deposit_wallet_id)))
     JOIN public.chain_assets asset ON ((asset.id = gap.chain_asset_id)))
     LEFT JOIN public.coins coin ON ((coin.id = asset.coin_id)));

COMMENT ON VIEW public.deposit_gaps IS
    'Rule: lists each deposit gap incident with its customer, asset, balances and state. Mechanism: read only: the '
    'console reads it. Without it: the console would show gaps without the customer and asset an operator decides '
    'by.';

GRANT SELECT ON TABLE public.deposit_gaps TO fiatless_admin;
