-- Rule: lists each wallet movement with its transaction's facts.
-- Mechanism: read only: the console reads it.
-- Without it: the console would show movements without their transaction's state.
CREATE OR REPLACE VIEW public.wallet_transactions AS
 SELECT (((((movement.wallet_id)::text || ':'::text) || (movement.chain_asset_id)::text) || ':'::text) || (movement.chain_transaction_id)::text) AS id,
    movement.wallet_id,
    movement.chain_asset_id,
    movement.chain_transaction_id,
    movement.blockchain_id,
    chain_tx.tx_hash,
    chain_tx.state,
    chain_tx.current_confirmation_count,
    chain_tx.required_confirmation_count,
    chain_tx.remaining_confirmation_count,
    chain_tx.progress_percent,
    chain_tx.scanner_stale,
    chain_tx.sender_address,
    chain_tx.recipient_address,
    chain_tx.fee,
    chain_tx.confirmed_at,
    (coin.symbol)::text AS symbol,
    movement.amount AS wallet_amount,
    movement.event_time,
    movement.block_position
   FROM (((public.wallet_movements movement
     CROSS JOIN LATERAL ( SELECT chain_tx_1.tx_hash,
            chain_tx_1.state,
            chain_tx_1.current_confirmation_count,
            chain_tx_1.required_confirmation_count,
            chain_tx_1.remaining_confirmation_count,
            chain_tx_1.progress_percent,
            chain_tx_1.scanner_stale,
            chain_tx_1.sender_address,
            chain_tx_1.recipient_address,
            chain_tx_1.fee,
            chain_tx_1.confirmed_at
           FROM public.chain_transactions chain_tx_1
          WHERE (chain_tx_1.id = movement.chain_transaction_id)
         OFFSET 0) chain_tx)
     JOIN public.chain_assets asset ON ((asset.id = movement.chain_asset_id)))
     LEFT JOIN public.coins coin ON ((coin.id = asset.coin_id)));

COMMENT ON VIEW public.wallet_transactions IS
    'Rule: lists each wallet movement with its transaction''s facts. Mechanism: read only: the console reads it. '
    'Without it: the console would show movements without their transaction''s state.';

GRANT SELECT ON TABLE public.wallet_transactions TO fiatless_admin;
