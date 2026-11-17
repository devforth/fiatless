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

-- Rollback: the console's movement and payment views and the custody evaluation read the history again; the kept rows go.
-- The lock and the evidence guard are the previous head's.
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

-- Version 111's rows: each wallet's effects per asset by index, never another address's history of the asset.
CREATE OR REPLACE VIEW public.wallet_transactions AS
SELECT
    wallet.id::text || ':' || asset.id::text || ':' || chain_tx.id::text AS id,
    wallet.id            AS wallet_id,
    asset.id             AS chain_asset_id,
    chain_tx.id          AS chain_transaction_id,
    chain_tx.blockchain_id,
    chain_tx.tx_hash,
    chain_tx.state,
    chain_tx.current_confirmation_count,
    chain_tx.required_confirmation_count,
    chain_tx.remaining_confirmation_count,
    chain_tx.progress_percent,
    chain_tx.confirmation_mode,
    chain_tx.current_phase,
    chain_tx.target_phase,
    chain_tx.scanner_stale,
    chain_tx.sender_address,
    chain_tx.recipient_address,
    chain_tx.fee,
    chain_tx.confirmed_at,
    COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
    COALESCE(SUM(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS wallet_amount,
    max(event.event_time)       AS event_time,
    max(event.block_position)   AS block_position
  FROM public.wallets AS wallet
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
 CROSS JOIN LATERAL (
       SELECT effect.event_id, effect.amount, effect.kind, effect.blockchain_id FROM public.chain_effects AS effect
        WHERE effect.chain_asset_id = asset.id
          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(wallet.address) ELSE wallet.address END
       OFFSET 0) AS effect
 CROSS JOIN LATERAL (
       SELECT event.status, event.event_time, event.block_position, event.chain_transaction_id, event.blockchain_id
         FROM public.chain_events AS event WHERE event.id = effect.event_id
       OFFSET 0) AS event
 CROSS JOIN LATERAL (
       SELECT chain_tx.id, chain_tx.blockchain_id, chain_tx.tx_hash, chain_tx.state, chain_tx.current_confirmation_count,
              chain_tx.required_confirmation_count, chain_tx.remaining_confirmation_count, chain_tx.progress_percent,
              chain_tx.confirmation_mode, chain_tx.current_phase, chain_tx.target_phase, chain_tx.scanner_stale,
              chain_tx.sender_address, chain_tx.recipient_address, chain_tx.fee, chain_tx.confirmed_at
         FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
       OFFSET 0) AS chain_tx
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE effect.kind IN ('balance_delta', 'fee') AND effect.blockchain_id = meta.blockchain_id
   AND event.blockchain_id = effect.blockchain_id AND chain_tx.blockchain_id = event.blockchain_id
 GROUP BY wallet.id, asset.id, chain_tx.id, chain_tx.blockchain_id, chain_tx.tx_hash,
          chain_tx.state, chain_tx.current_confirmation_count, chain_tx.required_confirmation_count,
          chain_tx.remaining_confirmation_count, chain_tx.progress_percent,
          chain_tx.confirmation_mode, chain_tx.current_phase, chain_tx.target_phase,
          chain_tx.scanner_stale, chain_tx.sender_address, chain_tx.recipient_address,
          chain_tx.fee, chain_tx.confirmed_at, coin.symbol, token.symbol, asset.asset_key;

-- Version 122's rows. Settled: each customer's requested assets by index, each customer's own (fenced: stale statistics
-- read every customer's transfers once per requested asset), the verdict by key (sqlfrag.OwnSpend). Pending: from the
-- pending payments, their verdict asked once per payment and asset.
CREATE OR REPLACE VIEW public.customer_payments AS
SELECT deposit.wallet_id::text || ':' || asset.id::text || ':' || payment.id::text AS id,
       deposit.id          AS deposit_wallet_id,
       deposit.external_id AS customer,
       deposit.address     AS deposit_address,
       payment.blockchain_id, asset.id AS chain_asset_id, payment.id AS chain_transaction_id, payment.tx_hash,
       COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
       COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent, payment.confirmation_mode,
       payment.current_phase, payment.target_phase, payment.scanner_stale,
       payment.sender_address, max(event.event_time) AS event_time, max(event.block_position) AS block_position,
       payment.confirmed_at
  FROM public.deposit_wallets AS deposit
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
 CROSS JOIN LATERAL (
       SELECT requested.chain_asset_id FROM public.deposit_wallet_requested_assets AS requested
        WHERE requested.deposit_wallet_id = deposit.id AND requested.blockchain_id = deposit.blockchain_id
       OFFSET 0) AS requested
  JOIN public.chain_assets AS asset ON asset.id = requested.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT effect.event_id, effect.amount, effect.kind, effect.blockchain_id FROM public.chain_effects AS effect
        WHERE effect.chain_asset_id = asset.id
          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END
       OFFSET 0) AS effect
 CROSS JOIN LATERAL (
       SELECT event.status, event.event_time, event.block_position, event.chain_transaction_id, event.blockchain_id
         FROM public.chain_events AS event WHERE event.id = effect.event_id
       OFFSET 0) AS event
 CROSS JOIN LATERAL (
       SELECT payment.id, payment.blockchain_id, payment.tx_hash, payment.state, payment.current_confirmation_count,
              payment.required_confirmation_count, payment.remaining_confirmation_count, payment.progress_percent,
              payment.confirmation_mode, payment.current_phase, payment.target_phase, payment.scanner_stale,
              payment.sender_address, payment.confirmed_at
         FROM public.chain_transactions AS payment WHERE payment.id = event.chain_transaction_id
       OFFSET 0) AS payment
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE deposit.wallet_id IS NOT NULL AND effect.kind IN ('balance_delta', 'fee')
   AND effect.blockchain_id = deposit.blockchain_id AND event.blockchain_id = deposit.blockchain_id
   AND payment.blockchain_id = deposit.blockchain_id AND payment.state NOT IN ('detected', 'confirming')
 GROUP BY deposit.id, asset.id, payment.id, payment.blockchain_id, payment.tx_hash, payment.state,
          payment.current_confirmation_count, payment.required_confirmation_count, payment.remaining_confirmation_count,
          payment.progress_percent, payment.confirmation_mode, payment.current_phase, payment.target_phase,
          payment.scanner_stale, payment.sender_address, payment.confirmed_at, coin.symbol, token.symbol
HAVING COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) > 0
   AND NOT COALESCE((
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
			   AND lower(own.address) = lower(spender.address)))))))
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

DROP TRIGGER unlinked_sweep_landings_follow_landings ON public.unlinked_sweep_landings;
DROP TRIGGER unsettled_payout_landings_follow_landings ON public.unsettled_payout_landings;
DROP TRIGGER bitcoin_sweep_transaction_links_settle_landings ON public.bitcoin_sweep_transaction_links;
DROP TRIGGER evm_sweep_transaction_links_settle_landings ON public.evm_sweep_transaction_links;
DROP TRIGGER project_asset_postings_settle_landings ON public.project_asset_postings;
DROP TRIGGER bitcoin_sweep_intents_queue_landings ON public.bitcoin_sweep_intents;
DROP TRIGGER evm_sweep_signed_transaction_intents_queue_landings ON public.evm_sweep_signed_transaction_intents;
DROP TRIGGER signed_transaction_intents_queue_landings ON public.signed_transaction_intents;
DROP TRIGGER chain_transactions_forget_landings ON public.chain_transactions;
DROP TRIGGER chain_transactions_requeue_landings ON public.chain_transactions;
DROP TRIGGER chain_transactions_queue_landings ON public.chain_transactions;
DROP FUNCTION public.settle_landings_of_links();
DROP FUNCTION public.settle_landings_of_postings();
DROP FUNCTION public.queue_landings_of_bitcoin_sweep_intents();
DROP FUNCTION public.queue_landings_of_sweep_intents();
DROP FUNCTION public.queue_landings_of_payout_intents();
DROP FUNCTION public.forget_landings_of_deleted_transactions();
DROP FUNCTION public.requeue_landings_of_changed_transaction();
DROP FUNCTION public.queue_landings_of_inserted_transactions();
DROP FUNCTION public.refresh_landings(uuid[]);
DROP TABLE public.unlinked_sweep_landings;
DROP TABLE public.unsettled_payout_landings;
DROP TRIGGER wallet_movements_follow_effects ON public.wallet_movements;
DROP TRIGGER chain_runtime_identities_recount_moved_wallet_movements ON public.chain_runtime_identities;
DROP TRIGGER chain_runtime_identities_recount_wallet_movements ON public.chain_runtime_identities;
DROP TRIGGER wallet_meta_recount_wallet_movements ON public.wallet_meta;
DROP TRIGGER wallets_recount_moved_wallet_movements ON public.wallets;
DROP TRIGGER wallets_forget_wallet_movements ON public.wallets;
DROP TRIGGER wallets_count_wallet_movements ON public.wallets;
DROP TRIGGER chain_events_recount_wallet_movements ON public.chain_events;
DROP TRIGGER chain_effects_recount_moved_wallet_movement ON public.chain_effects;
DROP TRIGGER chain_effects_recount_deleted_wallet_movements ON public.chain_effects;
DROP TRIGGER chain_effects_count_wallet_movements ON public.chain_effects;
DROP FUNCTION public.reject_direct_kept_row_write();
DROP FUNCTION public.recount_movements_of_changed_network();
DROP FUNCTION public.recount_movements_of_changed_wallet();
DROP FUNCTION public.forget_movements_of_deleted_wallets();
DROP FUNCTION public.count_movements_of_inserted_wallets();
DROP FUNCTION public.recount_wallet_movements_of_changed_events();
DROP FUNCTION public.recount_wallet_movements_of_moved_effect();
DROP FUNCTION public.recount_wallet_movements_of_deleted_effects();
DROP FUNCTION public.recount_wallet_movements_of_wallets(uuid[]);
DROP FUNCTION public.recount_wallet_movements(uuid[]);
DROP FUNCTION public.count_inserted_wallet_movements();
DROP TABLE public.wallet_movements;
DROP FUNCTION public.effect_address_spelling(text, text);

COMMIT;
