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

-- sqlfrag.SentByOwnWallet's verdict on a transaction's asset, stored when it confirms: readers ask one row, not the transfers.
-- No foreign keys: an insert's key check locks the transaction's row, which a claim holds while it waits for the posting
-- account the inserting worker holds (40P01).
CREATE TABLE public.own_spend_verdicts (
    chain_transaction_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    sent_by_own_wallet boolean NOT NULL,
    PRIMARY KEY (chain_transaction_id, chain_asset_id)
);
GRANT SELECT, INSERT, UPDATE ON public.own_spend_verdicts TO fiatless_runtime;

-- Every confirmed transaction's, as the worker judges it when it confirms.
WITH judged AS (
    SELECT payment.id AS chain_transaction_id, moved.chain_asset_id,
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
      FROM chain_transactions AS payment
     CROSS JOIN LATERAL unnest(ARRAY(
           SELECT DISTINCT effect.chain_asset_id
             FROM chain_events AS event
            CROSS JOIN LATERAL (
                  SELECT effect.chain_asset_id FROM chain_effects AS effect WHERE effect.event_id = event.id
                  OFFSET 0) AS effect
            WHERE event.chain_transaction_id = payment.id)) AS moved (chain_asset_id)
     WHERE payment.state = 'confirmed'
)
INSERT INTO own_spend_verdicts AS stored (chain_transaction_id, chain_asset_id, sent_by_own_wallet)
SELECT chain_transaction_id, chain_asset_id, own FROM judged
ON CONFLICT (chain_transaction_id, chain_asset_id) DO UPDATE SET sent_by_own_wallet = EXCLUDED.sent_by_own_wallet
 WHERE stored.sent_by_own_wallet IS DISTINCT FROM EXCLUDED.sent_by_own_wallet;

-- Version 111's rows in one arm: a filter or join on the wallet narrows the pairs before each pair's effects are read by
-- index, whatever the statistics say.
CREATE OR REPLACE VIEW public.wallet_asset_balances AS
SELECT
    wallet.id                          AS wallet_id,
    wallet.address                     AS address,
    meta.blockchain_id                 AS blockchain_id,
    asset.id                           AS chain_asset_id,
    asset.asset_key                    AS asset_key,
    asset.standard                     AS standard,
    asset.decimals                     AS decimals,
    coin.code                          AS coin_code,
    COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
    COALESCE(coin.name, token.name, asset.asset_key)     AS asset_name,
    COALESCE(coin.logo_url, token.logo_url)              AS logo_url,
    COALESCE(figure.confirmed_amount, 0) + COALESCE(gap.delta, 0) AS confirmed_amount,
    COALESCE(figure.pending_amount, 0)                   AS pending_amount,
    figure.transaction_count                             AS transaction_count,
    figure.last_activity_at                              AS last_activity_at,
    CASE WHEN figure.effects > 0 THEN history.status ELSE gap.history END AS history_sync_status,
    CASE WHEN figure.effects > 0 THEN COALESCE(history.status = 'completed', false)
         ELSE gap.history = 'completed' END              AS history_complete
  FROM public.wallets AS wallet
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  LEFT JOIN public.deposit_wallets AS deposit
    ON deposit.id = wallet.id AND deposit.wallet_id = wallet.id
   AND deposit.blockchain_id = meta.blockchain_id
  CROSS JOIN LATERAL (
    SELECT CASE WHEN deposit.id IS NOT NULL THEN deposit.history_sync_status
                WHEN wallet.address = meta.main_wallet THEN meta.history_sync_status
           END AS status
  ) AS history
  JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
 CROSS JOIN LATERAL (
       SELECT count(*) AS effects,
              SUM(effect.amount) FILTER (
                  WHERE event.status = 'canonical'
                    AND event.finality IN ('confirmed', 'finalized')
                    AND chain_tx.state = 'confirmed') AS confirmed_amount,
              SUM(effect.amount) FILTER (
                  WHERE event.status = 'canonical'
                    AND chain_tx.state IN ('detected', 'confirming')) AS pending_amount,
              count(DISTINCT chain_tx.id) FILTER (WHERE chain_tx.state <> 'reverted') AS transaction_count,
              max(event.event_time) FILTER (WHERE chain_tx.state <> 'reverted')       AS last_activity_at
         FROM (SELECT effect.event_id, effect.amount, effect.kind, effect.blockchain_id
                 FROM public.chain_effects AS effect
                WHERE effect.chain_asset_id = asset.id
                  AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(wallet.address)
                                            ELSE wallet.address END
               OFFSET 0) AS effect
        CROSS JOIN LATERAL (
              SELECT event.status, event.finality, event.event_time, event.chain_transaction_id, event.blockchain_id
                FROM public.chain_events AS event WHERE event.id = effect.event_id
              OFFSET 0) AS event
        CROSS JOIN LATERAL (
              SELECT chain_tx.id, chain_tx.state, chain_tx.blockchain_id
                FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
              OFFSET 0) AS chain_tx
        WHERE effect.blockchain_id = meta.blockchain_id AND effect.kind IN ('balance_delta', 'fee')
          AND event.blockchain_id = effect.blockchain_id AND chain_tx.blockchain_id = event.blockchain_id
       ) AS figure
  CROSS JOIN LATERAL (
       SELECT sum(gap.delta) AS delta, max(credited.history_sync_status)::character varying AS history
         FROM public.deposit_gap_incidents AS gap
         JOIN public.deposit_wallets AS credited ON credited.id = gap.deposit_wallet_id
        WHERE credited.wallet_id = wallet.id AND gap.chain_asset_id = asset.id AND gap.status = 'credited'
       ) AS gap
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE figure.effects > 0 OR gap.delta IS NOT NULL;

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

-- Version 124's rows; the verdict is read by key (sqlfrag.OwnSpend) on each payment's first arrival of the asset.
CREATE OR REPLACE VIEW public.unrequested_arrivals AS
SELECT tested.deposit_wallet_id, tested.blockchain_id, tested.chain_asset_id, tested.chain_transaction_id,
       tested.tx_hash, tested.block_position, tested.chain_effect_id, tested.amount
  FROM (SELECT numbered.deposit_wallet_id, numbered.blockchain_id, numbered.chain_asset_id,
               numbered.chain_transaction_id, numbered.tx_hash, numbered.block_position, numbered.chain_effect_id,
               numbered.amount,
               bool_or(numbered.sent) OVER (
                   PARTITION BY numbered.deposit_wallet_id, numbered.chain_asset_id, numbered.chain_transaction_id)
                   AS ours
          FROM (SELECT arrival.deposit_wallet_id, arrival.blockchain_id, arrival.chain_asset_id,
                       arrival.chain_transaction_id, arrival.tx_hash, arrival.block_position, arrival.chain_effect_id,
                       arrival.amount,
                       CASE WHEN row_number() OVER (
                                 PARTITION BY arrival.deposit_wallet_id, arrival.chain_asset_id,
                                              arrival.chain_transaction_id) = 1
                            THEN (WITH spent_event AS MATERIALIZED (
                                       SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
                                         FROM public.chain_events AS event
                                        WHERE event.chain_transaction_id = arrival.chain_transaction_id)
                                  SELECT COALESCE((
		SELECT verdict.sent_by_own_wallet FROM own_spend_verdicts AS verdict
		 WHERE verdict.chain_transaction_id = payment.id AND verdict.chain_asset_id = arrival.chain_asset_id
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
			SELECT 1 FROM spent_event AS spent_event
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
			       SELECT spent.address FROM spent_event AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = arrival.chain_asset_id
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
                                    FROM public.chain_transactions AS payment
                                   WHERE payment.id = arrival.chain_transaction_id)
                       END AS sent
                  FROM (SELECT deposit.id AS deposit_wallet_id, deposit.blockchain_id, effect.chain_asset_id,
                               payment.id AS chain_transaction_id, payment.tx_hash, event.block_position,
                               effect.id AS chain_effect_id, effect.amount
                          FROM public.deposit_wallets AS deposit
                          JOIN public.chain_runtime_identities AS runtime
                            ON runtime.blockchain_id = deposit.blockchain_id
                         CROSS JOIN LATERAL (
                                SELECT effect.id, effect.event_id, effect.blockchain_id, effect.chain_asset_id,
                                       effect.amount
                                  FROM public.chain_effects AS effect
                                 WHERE effect.blockchain_id = deposit.blockchain_id
                                   AND effect.address = CASE WHEN runtime.namespace = 'eip155'
                                                             THEN lower(deposit.address) ELSE deposit.address END
                                   AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
                                OFFSET 0) AS effect
                         CROSS JOIN LATERAL (
                                SELECT event.chain_transaction_id, event.blockchain_id, event.block_position,
                                       event.status, event.finality
                                  FROM public.chain_events AS event WHERE event.id = effect.event_id
                                OFFSET 0) AS event
                         CROSS JOIN LATERAL (
                                SELECT payment.id, payment.blockchain_id, payment.tx_hash, payment.state
                                  FROM public.chain_transactions AS payment WHERE payment.id = event.chain_transaction_id
                                OFFSET 0) AS payment
                         WHERE deposit.status = 'active'
                           AND event.blockchain_id = effect.blockchain_id AND event.status = 'canonical'
                           AND event.finality IN ('confirmed', 'finalized')
                           AND payment.blockchain_id = event.blockchain_id AND payment.state = 'confirmed'
                       ) AS arrival
               ) AS numbered
       ) AS tested
 WHERE NOT tested.ours;

COMMIT;
