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

-- Rollback: both views as version 53 had them. The lock and the evidence guard are version 33's,
-- unchanged: the head's down is the first statement of any rollback.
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

-- Version 51's view, verbatim.
CREATE OR REPLACE VIEW public.customer_payments AS
SELECT wt.id,
       deposit.id          AS deposit_wallet_id,
       deposit.external_id AS customer,
       deposit.address     AS deposit_address,
       wt.blockchain_id, wt.chain_asset_id, wt.chain_transaction_id, wt.tx_hash, wt.symbol,
       wt.wallet_amount    AS amount,
       wt.state, wt.current_confirmation_count, wt.required_confirmation_count,
       wt.remaining_confirmation_count, wt.progress_percent, wt.confirmation_mode,
       wt.current_phase, wt.target_phase, wt.scanner_stale,
       wt.sender_address, wt.event_time, wt.block_position, wt.confirmed_at
  FROM public.wallet_transactions AS wt
  JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = wt.wallet_id
  JOIN public.chain_transactions AS payment ON payment.id = wt.chain_transaction_id
 WHERE wt.wallet_amount > 0
   AND NOT ((EXISTS (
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
			  JOIN chain_effects AS spent
			    ON spent.event_id = spent_event.id AND spent.blockchain_id = spent_event.blockchain_id
			 WHERE spent_event.chain_transaction_id = payment.id AND spent.amount < 0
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
			SELECT 1 FROM chain_events AS spent_event
			  JOIN chain_effects AS spent
			    ON spent.event_id = spent_event.id AND spent.blockchain_id = spent_event.blockchain_id
			 WHERE spent_event.chain_transaction_id = payment.id AND spent.chain_asset_id = wt.chain_asset_id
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
			   AND lower(own.address) = lower(spent.address))))
			 GROUP BY spent.address
			HAVING sum(spent.amount) < 0));

-- Version 12's view, verbatim.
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
    SUM(effect.amount)          AS wallet_amount,
    max(event.event_time)       AS event_time,
    max(event.block_position)   AS block_position
  FROM public.wallets AS wallet
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.chain_effects AS effect
    ON effect.blockchain_id = meta.blockchain_id
   AND CASE WHEN runtime.namespace = 'eip155'
            THEN lower(effect.address) = lower(wallet.address)
            ELSE effect.address = wallet.address END
  JOIN public.chain_events AS event
    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
  JOIN public.chain_transactions AS chain_tx
    ON chain_tx.id = event.chain_transaction_id AND chain_tx.blockchain_id = event.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = effect.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE effect.kind IN ('balance_delta', 'fee')
 GROUP BY wallet.id, asset.id, chain_tx.id, chain_tx.blockchain_id, chain_tx.tx_hash,
          chain_tx.state, chain_tx.current_confirmation_count, chain_tx.required_confirmation_count,
          chain_tx.remaining_confirmation_count, chain_tx.progress_percent,
          chain_tx.confirmation_mode, chain_tx.current_phase, chain_tx.target_phase,
          chain_tx.scanner_stale, chain_tx.sender_address, chain_tx.recipient_address,
          chain_tx.fee, chain_tx.confirmed_at, coin.symbol, token.symbol, asset.asset_key;

COMMIT;
