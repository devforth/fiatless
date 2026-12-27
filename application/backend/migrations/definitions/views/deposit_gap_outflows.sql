-- Rule: lists, for each ledger-above-chain deposit gap, every credit at its address, with the deposit gap that opens
--   once it is taken back, the newest spend the ledger has not counted, as the credit door finds it, and what left the
--   address in no recorded transaction, by its readings.
-- Mechanism: read only: the console's gap page reads it, and the door that takes a credit back what left the address.
-- Without it: an operator could take a credit back without seeing the money that left the address, and hide the loss.
CREATE OR REPLACE VIEW public.deposit_gap_outflows AS
SELECT reading.id AS deposit_gap_id, credit.id AS credit_id, credit.credit_tx_hash,
       moved.tx_hash, moved.inclusion_position AS block_position, moved.block_time,
       trim_scale(credit.delta) AS credit_amount, credit.closed_at AS credited_at,
       trim_scale(credit.delta + reading.delta) AS gap_after, trim_scale(moved.lost) AS lost
  FROM (SELECT gap.id, gap.deposit_wallet_id, gap.chain_asset_id, gap.blockchain_id, gap.position AS to_position,
               gap.delta
          FROM public.deposit_gap_incidents AS gap WHERE gap.kind = 'ledger_above_chain') AS reading
  LEFT JOIN public.deposit_gap_incidents AS credit
    ON credit.deposit_wallet_id = reading.deposit_wallet_id AND credit.chain_asset_id = reading.chain_asset_id
   AND credit.status = 'credited'
 CROSS JOIN LATERAL (
	-- The confirmed movements at the address, and whether the ledger counts each.
	WITH movement AS (
	SELECT movement.chain_transaction_id, movement.amount, movement.before_floor, movement.block_position,
	       (movement.wallet_id IS NOT NULL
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
	                             AND visibility.blockchain_id = movement.blockchain_id))) AS counted
	  FROM (
	SELECT effect.id, effect.amount, effect.wallet_id, effect.address, transaction.id AS chain_transaction_id,
	       transaction.blockchain_id, event.block_position < holder.history_floor_position AS before_floor,
	       event.block_position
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
	   AND transaction.blockchain_id = event.blockchain_id AND transaction.state = 'confirmed') AS movement)
	SELECT spend.tx_hash, spend.inclusion_position, spend.block_time, fallen.lost
	  -- Every fall of the unseen money, the chain's balance less what the ledger recorded at or below that block, between
	  -- the credited gaps' readings, as they were read, and the open alarm's.
	  FROM (SELECT sum(greatest(step.before - step.unseen, 0)) AS lost
	          FROM (SELECT seen.unseen, lag(seen.unseen, 1, 0::numeric) OVER (ORDER BY seen.detected_at) AS before
	                  FROM (SELECT gap.detected_at, gap.chain_balance - COALESCE((
	                               SELECT sum(movement.amount) FROM movement
	                                WHERE movement.counted AND movement.block_position <= gap.position), 0) AS unseen
	                          FROM public.deposit_gap_incidents AS gap
	                         WHERE gap.deposit_wallet_id = reading.deposit_wallet_id
	                           AND gap.chain_asset_id = reading.chain_asset_id AND gap.status <> 'resolved'
	                           -- But a credit that a person took back as the whole excess though money had left by the
	                           -- readings: a node's wrong answer, whose end is no loss of a later credit.
	                           AND NOT EXISTS (
	                               SELECT 1 FROM public.ledger_postings AS reversal
	                                 JOIN public.audit_events AS taken ON taken.id = reversal.audit_event_id
	                                WHERE reversal.id = gap.reversal_posting_id
	                                  AND (taken.metadata ->> 'excess')::numeric = gap.delta
	                                  AND (taken.metadata ->> 'lost')::numeric > 0)) AS seen) AS step) AS fallen
	  LEFT JOIN LATERAL (
	        SELECT spent.tx_hash, spent.inclusion_position, block.block_time
	          FROM movement
	          JOIN public.chain_transactions AS spent ON spent.id = movement.chain_transaction_id
	          LEFT JOIN public.chain_blocks AS block ON block.id = spent.inclusion_block_id
	         WHERE movement.amount < 0 AND movement.before_floor IS NOT TRUE AND NOT movement.counted
	           AND movement.block_position <= reading.to_position
	         ORDER BY spent.inclusion_position DESC, spent.tx_hash LIMIT 1) AS spend ON true) AS moved;

GRANT SELECT ON TABLE public.deposit_gap_outflows TO fiatless_admin, fiatless_runtime;
