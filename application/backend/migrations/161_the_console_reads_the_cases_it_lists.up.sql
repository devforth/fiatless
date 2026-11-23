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

-- The Cases page lists undecided arrivals and sweep cases, and what each customer address asked for.
GRANT SELECT ON TABLE public.unrequested_arrivals, public.unrequested_arrival_incidents,
    public.unrequested_arrival_payments, public.evm_sweep_reconciliation_cases,
    public.deposit_wallet_requested_assets TO fiatless_admin;

-- Each asset's coin symbol, so the console names an asset without reading chain_assets or the legacy tokens.
CREATE VIEW public.chain_asset_symbols AS
SELECT asset.id AS chain_asset_id, coin.symbol
  FROM public.chain_assets AS asset
  JOIN public.coins AS coin ON coin.id = asset.coin_id;

ALTER VIEW public.chain_asset_symbols OWNER TO fiatless_schema_owner;

GRANT SELECT ON TABLE public.chain_asset_symbols TO fiatless_admin;

-- Per alarm where the ledger counts more at a customer address: the credited gap it repeats (counted twice), and the
-- newest confirmed spend at the address up to its block that the ledger never debited, as the credit door finds one
-- (depositrecon's confirmedMovementsAt, and its LedgerCounts verbatim). No address leaves the view. Each step reads by
-- key in an OFFSET 0 lateral, the address's effects first: joined freely, stale statistics drove the walk from the
-- network's events and read every effect of the network.
CREATE VIEW public.deposit_gap_outflows AS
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
	             JOIN project_chain_transactions AS visibility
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

ALTER VIEW public.deposit_gap_outflows OWNER TO fiatless_schema_owner;

GRANT SELECT ON TABLE public.deposit_gap_outflows TO fiatless_admin;

COMMIT;
