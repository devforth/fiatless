-- Rule: lists each confirmed arrival at a deposit address in an asset it does not accept, that our own wallets did
--   not send and no operator decided yet.
-- Mechanism: read only: the console's arrival doors and the incident pass read it.
-- Without it: money sent in the wrong asset would sit unseen, neither credited nor returned.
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
		SELECT verdict.sent_by_own_wallet FROM public.own_spend_verdicts AS verdict
		 WHERE verdict.chain_transaction_id = payment.id AND verdict.chain_asset_id = arrival.chain_asset_id
		   AND payment.state = 'confirmed'),
		((EXISTS (
			SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM public.chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM spent_event AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM public.chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM public.chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM spent_event AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM public.chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = arrival.chain_asset_id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM public.chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM public.wallets AS own JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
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

COMMENT ON VIEW public.unrequested_arrivals IS
    'Rule: lists each confirmed arrival at a deposit address in an asset it does not accept, that our own wallets '
    'did not send and no operator decided yet. Mechanism: read only: the console''s arrival doors and the incident '
    'pass read it. Without it: money sent in the wrong asset would sit unseen, neither credited nor returned.';

GRANT SELECT ON TABLE public.unrequested_arrivals TO fiatless_runtime;
GRANT SELECT ON TABLE public.unrequested_arrivals TO fiatless_admin;
