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

-- The confirmation claim's order: under the (state, updated_at) index alone each claim sorted the whole backlog.
CREATE INDEX idx_chain_transactions_pending_by_age
    ON public.chain_transactions (blockchain_id, created_at, id)
    WHERE state IN ('detected', 'confirming');

-- Each payment's share of an open incident, whose amount is their sum. No foreign key to the payment: its check would
-- wait on the payment's row, which a confirmation holds while it waits for the wallet's lock.
CREATE TABLE public.unrequested_arrival_payments (
    incident_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    amount numeric NOT NULL,
    CONSTRAINT unrequested_arrival_payments_pkey PRIMARY KEY (incident_id, chain_transaction_id),
    CONSTRAINT fk_unrequested_arrival_payments_incident
        FOREIGN KEY (incident_id) REFERENCES public.unrequested_arrival_incidents (id),
    CONSTRAINT ck_unrequested_arrival_payments_amount CHECK (
        amount > 0 AND amount <> 'Infinity'::numeric AND amount::text <> 'NaN')
);

ALTER TABLE public.unrequested_arrival_payments OWNER TO fiatless_schema_owner;

GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.unrequested_arrival_payments TO fiatless_runtime;

-- Version 122's rows, each read by key, the own-spend test once per payment and asset (partitioned by wallet too, so a
-- reader's wallet and asset still reach the address). Grants are kept.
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
                                  SELECT ((EXISTS (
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
			   AND lower(own.address) = lower(spender.address))))))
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
