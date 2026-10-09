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

-- Money of an active asset that arrives at a customer address naming no wallet (an asset the address did not request)
-- is an operator incident. Nothing credits it automatically: an operator accepts it for the customer or dismisses it.

-- Confirmed money at an active customer address that names no wallet, in any asset the network decodes. The NOT below
-- is sqlfrag.SentByOwnWallet verbatim: our own top-ups and what they leave behind never count.
CREATE VIEW public.unrequested_arrivals AS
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
 WHERE deposit.status = 'active'
   AND effect.wallet_id IS NULL AND effect.kind = 'balance_delta' AND effect.amount > 0
   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
   AND payment.state = 'confirmed'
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
			 WHERE spent_event.chain_transaction_id = payment.id AND spent.chain_asset_id = effect.chain_asset_id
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

ALTER VIEW public.unrequested_arrivals OWNER TO fiatless_schema_owner;

-- One per wallet and asset while open; amount is what is undecided there, then what the decision covered.
CREATE TABLE public.unrequested_arrival_incidents (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    amount numeric NOT NULL,
    status text NOT NULL DEFAULT 'open',
    detected_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    last_seen_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    closed_at timestamp with time zone,
    -- The decision, all or nothing: the person, why, and the audit row.
    decided_by text,
    decision_reason text,
    audit_event_id uuid,
    CONSTRAINT unrequested_arrival_incidents_pkey PRIMARY KEY (id),
    CONSTRAINT fk_unrequested_arrival_incidents_wallet
        FOREIGN KEY (deposit_wallet_id, blockchain_id) REFERENCES public.deposit_wallets (id, blockchain_id),
    CONSTRAINT fk_unrequested_arrival_incidents_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_unrequested_arrival_incidents_audit FOREIGN KEY (audit_event_id) REFERENCES public.audit_events (id),
    CONSTRAINT ck_unrequested_arrival_incidents_status CHECK (status IN ('open', 'accepted', 'dismissed', 'resolved')),
    CONSTRAINT ck_unrequested_arrival_incidents_amount CHECK (
        amount > 0 AND amount <> 'Infinity'::numeric AND amount::text <> 'NaN'),
    CONSTRAINT ck_unrequested_arrival_incidents_closed CHECK (
        (status = 'open') = (closed_at IS NULL) AND (closed_at IS NULL OR closed_at >= detected_at)
        AND last_seen_at >= detected_at),
    CONSTRAINT ck_unrequested_arrival_incidents_decision CHECK (
        (status IN ('accepted', 'dismissed')) = (audit_event_id IS NOT NULL)
        AND (audit_event_id IS NULL) = (decided_by IS NULL)
        AND (audit_event_id IS NULL) = (decision_reason IS NULL)
        AND (decided_by IS NULL OR btrim(decided_by) <> '')
        AND (decision_reason IS NULL OR btrim(decision_reason) <> ''))
);

ALTER TABLE public.unrequested_arrival_incidents OWNER TO fiatless_schema_owner;

CREATE UNIQUE INDEX uq_unrequested_arrival_incidents_open
    ON public.unrequested_arrival_incidents (deposit_wallet_id, chain_asset_id) WHERE status = 'open';
CREATE INDEX idx_unrequested_arrival_incidents_decided
    ON public.unrequested_arrival_incidents (deposit_wallet_id, chain_asset_id) WHERE status IN ('accepted', 'dismissed');

-- A closed incident is evidence of what was decided and by whom.
CREATE FUNCTION public.guard_unrequested_arrival_incident() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF OLD.status <> 'open' THEN
        RAISE EXCEPTION 'unrequested arrival incident % is already %', OLD.id, OLD.status
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.guard_unrequested_arrival_incident() OWNER TO fiatless_schema_owner;

CREATE TRIGGER unrequested_arrival_incidents_guard
    BEFORE UPDATE ON public.unrequested_arrival_incidents
    FOR EACH ROW EXECUTE FUNCTION public.guard_unrequested_arrival_incident();

GRANT SELECT ON TABLE public.unrequested_arrivals TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.unrequested_arrival_incidents TO fiatless_runtime;

-- What arrived before this version, of an active asset, as the confirmation worker raises it.
INSERT INTO public.unrequested_arrival_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, amount)
SELECT arrival.blockchain_id, arrival.deposit_wallet_id, arrival.chain_asset_id, sum(arrival.amount)
  FROM public.unrequested_arrivals AS arrival
  JOIN public.chain_asset_states AS state
    ON state.chain_asset_id = arrival.chain_asset_id AND state.blockchain_id = arrival.blockchain_id
 WHERE state.state = 'active'
 GROUP BY arrival.blockchain_id, arrival.deposit_wallet_id, arrival.chain_asset_id;

COMMIT;
