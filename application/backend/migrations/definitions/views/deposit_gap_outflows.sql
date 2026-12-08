-- Rule: lists, for each ledger-above-chain deposit gap, its credit and the spends the ledger has not counted, as
--   the credit door finds them.
-- Mechanism: read only: the console's gap page reads it.
-- Without it: an operator could credit a gap without seeing the spends that explain it.
CREATE OR REPLACE VIEW public.deposit_gap_outflows AS
SELECT reading.id AS deposit_gap_id, credit.id AS credit_id, credit.credit_tx_hash,
       spend.tx_hash, spend.inclusion_position AS block_position, spend.block_time
  FROM (SELECT gap.id, gap.deposit_wallet_id, gap.chain_asset_id, gap.blockchain_id, gap.position AS to_position,
               gap.delta
          FROM public.deposit_gap_incidents AS gap WHERE gap.kind = 'ledger_above_chain') AS reading
  LEFT JOIN LATERAL (
        SELECT credit.id, credit.credit_tx_hash FROM public.deposit_gap_incidents AS credit
         WHERE credit.deposit_wallet_id = reading.deposit_wallet_id AND credit.chain_asset_id = reading.chain_asset_id
           AND credit.status = 'credited' AND credit.delta = -reading.delta
         ORDER BY credit.closed_at DESC, credit.id LIMIT 1) AS credit ON true
  LEFT JOIN LATERAL (
        SELECT landed.tx_hash, landed.inclusion_position, landed.block_time
          FROM (
	SELECT movement.chain_transaction_id FROM (
	SELECT effect.id, effect.amount, effect.wallet_id, effect.address, transaction.id AS chain_transaction_id,
	       transaction.blockchain_id, event.block_position < holder.history_floor_position AS before_floor
	  FROM public.deposit_wallets AS holder
	  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = holder.blockchain_id
	 CROSS JOIN LATERAL (
	       SELECT effect.id, effect.amount, effect.wallet_id, effect.address, effect.event_id, effect.blockchain_id,
	              effect.kind
	         FROM public.chain_effects AS effect
	        WHERE effect.chain_asset_id = reading.chain_asset_id
	          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(holder.address) ELSE holder.address END
	       OFFSET 0) AS effect
	 CROSS JOIN LATERAL (
	       SELECT event.chain_transaction_id, event.blockchain_id, event.status, event.finality, event.block_position
	         FROM public.chain_events AS event WHERE event.id = effect.event_id OFFSET 0) AS event
	 CROSS JOIN LATERAL (
	       SELECT transaction.id, transaction.blockchain_id, transaction.state
	         FROM public.chain_transactions AS transaction WHERE transaction.id = event.chain_transaction_id
	       OFFSET 0) AS transaction
	 WHERE holder.id = reading.deposit_wallet_id AND effect.blockchain_id = holder.blockchain_id
	   AND effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id
	   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
	   AND transaction.blockchain_id = event.blockchain_id AND transaction.state = 'confirmed'
	   AND event.block_position <= reading.to_position) AS movement
	 WHERE movement.amount < 0 AND movement.before_floor IS NOT TRUE AND NOT (movement.wallet_id IS NOT NULL
	OR EXISTS (SELECT 1 FROM public.ledger_postings AS posting WHERE posting.chain_effect_id = movement.id)
	OR EXISTS (SELECT 1 FROM (SELECT public.effect_address_spelling(runtime.namespace, COALESCE(moved.source_address, signer.main_address))
	       AS source, public.effect_address_spelling(runtime.namespace, moved.destination_address) AS destination
	  FROM (SELECT landed.blockchain_id, landed.tx_hash FROM public.chain_transactions AS landed
	         WHERE landed.id = movement.chain_transaction_id OFFSET 0) AS landed
	 CROSS JOIN LATERAL (SELECT intent.withdrawal_id, intent.blockchain_id FROM public.signed_transaction_intents AS intent
	        WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
	 CROSS JOIN LATERAL (SELECT moved.blockchain_id, moved.kind, moved.source_address, moved.destination_address
	          FROM public.withdrawals AS moved WHERE moved.id = intent.withdrawal_id OFFSET 0) AS moved
	 CROSS JOIN LATERAL (SELECT signer.main_address FROM public.chain_signer_bindings AS signer
	        WHERE signer.blockchain_id = landed.blockchain_id OFFSET 0) AS signer
	  LEFT JOIN LATERAL (SELECT runtime.namespace FROM public.chain_runtime_identities AS runtime
	        WHERE runtime.blockchain_id = landed.blockchain_id OFFSET 0) AS runtime ON true
	 WHERE intent.blockchain_id = landed.blockchain_id AND moved.blockchain_id = landed.blockchain_id
	   AND moved.kind <> 'payout'
	 LIMIT 1) AS leg
	            WHERE btrim(movement.address) IN (leg.source, leg.destination)
	              AND EXISTS (SELECT 1 FROM public.ledger_chain_transaction_roles AS visibility
	                           WHERE visibility.chain_transaction_id = movement.chain_transaction_id
	                             AND visibility.blockchain_id = movement.blockchain_id)))
	OFFSET 0) AS uncounted
         CROSS JOIN LATERAL (
               SELECT spent.tx_hash, spent.inclusion_position, block.block_time
                 FROM public.chain_transactions AS spent
                 LEFT JOIN public.chain_blocks AS block ON block.id = spent.inclusion_block_id
                WHERE spent.id = uncounted.chain_transaction_id) AS landed
         ORDER BY landed.inclusion_position DESC, landed.tx_hash LIMIT 1) AS spend ON true;

COMMENT ON VIEW public.deposit_gap_outflows IS
    'Rule: lists, for each ledger-above-chain deposit gap, its credit and the spends the ledger has not counted, as'
    ' the credit door finds them. Mechanism: read only: the console''s gap page reads it. Without it: an operator '
    'could credit a gap without seeing the spends that explain it.';

GRANT SELECT ON TABLE public.deposit_gap_outflows TO fiatless_admin;
