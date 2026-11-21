BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: a payout's status move finds its transactions by network and hash again, as migration 141 wrote it, and
-- customer_payments joins each customer's requests again, as migration 143 wrote it. The lock and the evidence guard are
-- the previous head's.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

CREATE OR REPLACE FUNCTION public.queue_late_work_of_payout()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT landed.id, landed.blockchain_id
      FROM public.signed_transaction_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
     WHERE intent.withdrawal_id = NEW.id
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$function$;

-- Version 143's view, its settled arm joining the customer's requests.
CREATE OR REPLACE VIEW public.customer_payments AS
SELECT movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
       deposit.id          AS deposit_wallet_id,
       deposit.external_id AS customer,
       deposit.address     AS deposit_address,
       deposit.blockchain_id, movement.chain_asset_id, movement.chain_transaction_id, payment.tx_hash,
       COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
       movement.amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent, payment.confirmation_mode,
       payment.current_phase, payment.target_phase, payment.scanner_stale,
       payment.sender_address, movement.event_time, movement.block_position,
       payment.confirmed_at
  FROM public.wallet_movements AS movement
  -- The network is the deposit's (its wallet's): the movements' network index ANDed into each customer's movements
  -- read all of the network's once per customer on absent statistics.
  JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = movement.wallet_id
  JOIN public.deposit_wallet_requested_assets AS requested
    ON requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = movement.chain_asset_id
   AND requested.blockchain_id = deposit.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = movement.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT payment.id, payment.blockchain_id, payment.tx_hash, payment.state, payment.current_confirmation_count,
              payment.required_confirmation_count, payment.remaining_confirmation_count, payment.progress_percent,
              payment.confirmation_mode, payment.current_phase, payment.target_phase, payment.scanner_stale,
              payment.sender_address, payment.confirmed_at
         FROM public.chain_transactions AS payment WHERE payment.id = movement.chain_transaction_id
       OFFSET 0) AS payment
 CROSS JOIN LATERAL (
       SELECT COALESCE((
		SELECT verdict.sent_by_own_wallet FROM own_spend_verdicts AS verdict
		 WHERE verdict.chain_transaction_id = payment.id AND verdict.chain_asset_id = asset.id
		   AND payment.state = 'confirmed'),
		((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM chain_events AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = asset.id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spender.address))))))) AS own
       OFFSET 0) AS judged
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE movement.amount > 0 AND payment.state NOT IN ('detected', 'confirming') AND NOT judged.own
UNION ALL
SELECT deposit.wallet_id::text || ':' || asset.id::text || ':' || payment.id::text,
       deposit.id, deposit.external_id, deposit.address,
       payment.blockchain_id, asset.id, payment.id, payment.tx_hash,
       COALESCE(coin.symbol, token.symbol, asset.asset_key), paid.amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent, payment.confirmation_mode,
       payment.current_phase, payment.target_phase, payment.scanner_stale,
       payment.sender_address, paid.event_time, paid.block_position, payment.confirmed_at
  FROM public.chain_transactions AS payment
 CROSS JOIN LATERAL (
       SELECT moved.chain_asset_id, ((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM chain_events AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = moved.chain_asset_id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spender.address)))))) AS own
         FROM (SELECT DISTINCT effect.chain_asset_id
                 FROM public.chain_events AS event
                CROSS JOIN LATERAL (
                      SELECT effect.chain_asset_id FROM public.chain_effects AS effect WHERE effect.event_id = event.id
                      OFFSET 0) AS effect
                WHERE event.chain_transaction_id = payment.id) AS moved
       OFFSET 0) AS judged
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = payment.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = judged.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT deposit.id AS deposit_wallet_id,
              COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
              max(event.event_time) AS event_time, max(event.block_position) AS block_position
         FROM (SELECT event.id, event.status, event.event_time, event.block_position, event.blockchain_id
                 FROM public.chain_events AS event WHERE event.chain_transaction_id = payment.id
               OFFSET 0) AS event
        CROSS JOIN LATERAL (
              SELECT effect.amount, effect.address, effect.chain_asset_id, effect.kind, effect.blockchain_id
                FROM public.chain_effects AS effect WHERE effect.event_id = event.id
              OFFSET 0) AS effect
        CROSS JOIN LATERAL (
              SELECT deposit.id, deposit.wallet_id, deposit.address, deposit.blockchain_id
                FROM public.deposit_wallets AS deposit WHERE lower(deposit.address) = lower(effect.address)
              OFFSET 0) AS deposit
        CROSS JOIN LATERAL (
              SELECT requested.blockchain_id FROM public.deposit_wallet_requested_assets AS requested
               WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = judged.chain_asset_id
              OFFSET 0) AS requested
        WHERE NOT judged.own AND event.blockchain_id = payment.blockchain_id
          AND effect.chain_asset_id = judged.chain_asset_id AND effect.kind IN ('balance_delta', 'fee')
          AND effect.blockchain_id = payment.blockchain_id
          AND deposit.blockchain_id = payment.blockchain_id AND deposit.wallet_id IS NOT NULL
          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END
          AND requested.blockchain_id = deposit.blockchain_id
        GROUP BY deposit.id
       HAVING COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) > 0) AS paid
  JOIN public.deposit_wallets AS deposit ON deposit.id = paid.deposit_wallet_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE payment.state IN ('detected', 'confirming');

COMMIT;
