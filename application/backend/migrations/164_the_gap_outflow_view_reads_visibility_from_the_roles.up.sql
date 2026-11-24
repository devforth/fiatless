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

-- The console's outflow view reads visibility from the roles, as depositrecon's LedgerCounts does, so neither
-- reads project_chain_transactions, a mirror of the roles.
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
	OR EXISTS (SELECT 1 FROM project_asset_postings AS posting WHERE posting.chain_effect_id = movement.id)
	OR EXISTS (SELECT 1 FROM evm_sweep_transaction_links AS link
	             JOIN project_chain_transaction_roles AS visibility
	               ON visibility.chain_transaction_id = link.chain_transaction_id
	              AND visibility.blockchain_id = link.blockchain_id
	            WHERE link.chain_transaction_id = movement.chain_transaction_id
	              AND link.blockchain_id = movement.blockchain_id
	              AND btrim(movement.address) IN (link.source_address, link.destination_address)))
	OFFSET 0) AS uncounted
         CROSS JOIN LATERAL (
               SELECT spent.tx_hash, spent.inclusion_position, block.block_time
                 FROM public.chain_transactions AS spent
                 LEFT JOIN public.chain_blocks AS block ON block.id = spent.inclusion_block_id
                WHERE spent.id = uncounted.chain_transaction_id) AS landed
         ORDER BY landed.inclusion_position DESC, landed.tx_hash LIMIT 1) AS spend ON true;

COMMIT;
