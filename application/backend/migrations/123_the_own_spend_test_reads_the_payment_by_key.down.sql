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

-- Rollback: the own-spend test reads the payment's effects joined to the asset's again.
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

CREATE OR REPLACE VIEW public.unrequested_arrivals AS
SELECT deposit.id AS deposit_wallet_id, deposit.blockchain_id, effect.chain_asset_id,
       payment.id AS chain_transaction_id, payment.tx_hash, event.block_position,
       effect.id AS chain_effect_id, effect.amount
  FROM public.deposit_wallets AS deposit
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
  JOIN public.chain_effects AS effect
    ON effect.blockchain_id = deposit.blockchain_id
   AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END
  JOIN public.chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
  JOIN public.chain_transactions AS payment
    ON payment.id = event.chain_transaction_id AND payment.blockchain_id = event.blockchain_id
  JOIN (
       SELECT DISTINCT paid.deposit_wallet_id, paid.blockchain_id, paid.chain_asset_id, paid.chain_transaction_id
         FROM (
              SELECT DISTINCT deposit.id AS deposit_wallet_id, deposit.blockchain_id, effect.chain_asset_id,
                     event.chain_transaction_id
                FROM public.deposit_wallets AS deposit
                JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
                JOIN public.chain_effects AS effect
                  ON effect.blockchain_id = deposit.blockchain_id
                 AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address)
                                           ELSE deposit.address END
                JOIN public.chain_events AS event
                  ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
               WHERE deposit.status = 'active'
                 AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
                 AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
              ) AS paid
         JOIN public.chain_transactions AS payment
           ON payment.id = paid.chain_transaction_id AND payment.blockchain_id = paid.blockchain_id
        WHERE payment.state = 'confirmed'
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
			 WHERE spent_event.chain_transaction_id = payment.id AND spent.chain_asset_id = paid.chain_asset_id
			   AND spent_event.status <> 'orphaned'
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
			HAVING sum(spent.amount) < 0))
       ) AS unrequested
    ON unrequested.deposit_wallet_id = deposit.id AND unrequested.blockchain_id = deposit.blockchain_id
   AND unrequested.chain_asset_id = effect.chain_asset_id AND unrequested.chain_transaction_id = payment.id
 WHERE deposit.status = 'active'
   AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
   AND payment.state = 'confirmed';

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
  JOIN public.deposit_wallet_requested_assets AS requested
    ON requested.deposit_wallet_id = deposit.id
   AND requested.blockchain_id = deposit.blockchain_id
   AND requested.chain_asset_id = wt.chain_asset_id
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
			   AND spent_event.status <> 'orphaned'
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

COMMIT;
