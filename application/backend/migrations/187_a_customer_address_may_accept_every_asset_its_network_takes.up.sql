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

-- A customer address created without a list accepts every asset its network takes deposits in, one turned on later
-- too: a mode, not a snapshot. Part of the request it was created by, so a repeat of that request compares to it.
ALTER TABLE public.deposit_wallets ADD COLUMN accepts_all_assets boolean NOT NULL DEFAULT false;

-- The all-assets addresses of a network in id order, as the sweep planner pages an asset's addresses.
CREATE INDEX idx_deposit_wallets_all_assets ON public.deposit_wallets USING btree (blockchain_id, id)
    WHERE accepts_all_assets;

-- The one rule of what a customer address accepts, so what is credited there: the assets it requested or an operator
-- accepted there, and on an all-assets address each asset active with deposits on now. Each pair once.
CREATE VIEW public.deposit_wallet_accepted_assets AS
SELECT requested.deposit_wallet_id, requested.blockchain_id, requested.chain_asset_id, requested.allowlist_revision,
       requested.created_at
  FROM public.deposit_wallet_requested_assets AS requested
UNION ALL
SELECT deposit.id, deposit.blockchain_id, state.chain_asset_id, state.allowlist_revision, deposit.created_at
  FROM public.deposit_wallets AS deposit
  JOIN public.chain_asset_states AS state ON state.blockchain_id = deposit.blockchain_id
 WHERE deposit.accepts_all_assets AND state.state = 'active' AND state.deposit_enabled
   AND NOT EXISTS (SELECT 1 FROM public.deposit_wallet_requested_assets AS requested
                    WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = state.chain_asset_id);

GRANT SELECT ON public.deposit_wallet_accepted_assets TO fiatless_runtime, fiatless_admin;

CREATE OR REPLACE FUNCTION public.protect_deposit_wallet_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.external_id IS DISTINCT FROM OLD.external_id OR
       NEW.requested_address_type IS DISTINCT FROM OLD.requested_address_type OR
       NEW.accepts_all_assets IS DISTINCT FROM OLD.accepts_all_assets OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'deposit wallet command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.wallet_id IS NOT NULL AND (
       NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.actual_address_type IS DISTINCT FROM OLD.actual_address_type OR
       NEW.routing_tag IS DISTINCT FROM OLD.routing_tag) THEN
        RAISE EXCEPTION 'allocated deposit wallet identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status = 'failed' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'failed deposit wallet command is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('allocating', 'failed')) OR
        (OLD.status = 'allocating' AND NEW.status IN ('queued', 'active', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid deposit wallet status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.name_requested_effect_at_insert() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    effects uuid[];
    deposits uuid[];
    wallets uuid[];
    assets uuid[];
    named uuid[];
    owners uuid[];
BEGIN
    -- As the writer's resolveWallet matches: one wallet per address on a network (uq_wallet_meta_blockchain). Each
    -- effect finds its wallet by address, then its deposit by wallet; OFFSET 0 keeps the planner from scanning the
    -- network's active deposits once per effect instead.
    SELECT array_agg(effect.id), array_agg(deposit.id), array_agg(deposit.wallet_id), array_agg(effect.chain_asset_id)
      INTO effects, deposits, wallets, assets
      FROM inserted AS effect
     CROSS JOIN LATERAL (
            SELECT wallet.id, wallet.meta_id, false AS folded
              FROM public.wallets AS wallet
             WHERE wallet.address = effect.address
               AND NOT EXISTS (SELECT 1 FROM public.chain_runtime_identities AS runtime
                                WHERE runtime.blockchain_id = effect.blockchain_id AND runtime.namespace = 'eip155')
            UNION ALL
            SELECT wallet.id, wallet.meta_id, true
              FROM public.wallets AS wallet
             WHERE lower(btrim(wallet.address)) = effect.address
               AND EXISTS (SELECT 1 FROM public.chain_runtime_identities AS runtime
                            WHERE runtime.blockchain_id = effect.blockchain_id AND runtime.namespace = 'eip155')
           ) AS wallet
     CROSS JOIN LATERAL (SELECT deposit.id, deposit.wallet_id, deposit.blockchain_id, deposit.status, deposit.address
                           FROM public.deposit_wallets AS deposit WHERE deposit.wallet_id = wallet.id OFFSET 0) AS deposit
      JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
     WHERE effect.wallet_id IS NULL AND meta.blockchain_id = effect.blockchain_id
       AND deposit.blockchain_id = meta.blockchain_id AND deposit.status = 'active'
       AND CASE WHEN wallet.folded THEN lower(btrim(deposit.address)) ELSE deposit.address END = effect.address;
    IF effects IS NULL THEN
        RETURN NULL;
    END IF;
    PERFORM pg_advisory_xact_lock_shared(naming.key)
       FROM (SELECT DISTINCT public.unrequested_arrival_naming_key(held.deposit_wallet_id, held.chain_asset_id) AS key
               FROM unnest(deposits, assets) AS held(deposit_wallet_id, chain_asset_id)
              ORDER BY 1) AS naming;
    -- Read after the locks, so a decision requesting the asset there has committed.
    SELECT array_agg(held.effect_id), array_agg(held.wallet_id) INTO named, owners
      FROM unnest(effects, deposits, wallets, assets) AS held(effect_id, deposit_wallet_id, wallet_id, chain_asset_id)
     WHERE EXISTS (SELECT 1 FROM public.deposit_wallet_accepted_assets AS requested
                    WHERE requested.deposit_wallet_id = held.deposit_wallet_id
                      AND requested.chain_asset_id = held.chain_asset_id);
    IF named IS NULL THEN
        RETURN NULL;
    END IF;
    WITH renamed AS (
        UPDATE public.chain_effects AS effect SET wallet_id = owner.wallet_id
          FROM unnest(named, owners) AS owner(effect_id, wallet_id)
         WHERE effect.id = ANY (named) AND effect.id = owner.effect_id AND effect.wallet_id IS NULL
        RETURNING effect.event_id
    )
    -- As the writer does for an owned effect: without it the credit is never posted.
    INSERT INTO public.project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
    SELECT DISTINCT event.chain_transaction_id, event.blockchain_id, 'deposit'
      FROM renamed JOIN public.chain_events AS event ON event.id = renamed.event_id
     WHERE event.chain_transaction_id IS NOT NULL
    ON CONFLICT (chain_transaction_id, role) DO NOTHING;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE VIEW public.customer_payments AS
SELECT movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
       deposit.id          AS deposit_wallet_id,
       deposit.external_id AS customer,
       deposit.address     AS deposit_address,
       deposit.blockchain_id, movement.chain_asset_id, movement.chain_transaction_id, payment.tx_hash,
       coin.symbol::character varying AS symbol,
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
  -- The asset the customer's address accepts, by key, as the pending arm reads it: joined, statistics on one table of
  -- the join and none on the others read every accepted asset once per movement.
 CROSS JOIN LATERAL (
       SELECT requested.blockchain_id FROM public.deposit_wallet_accepted_assets AS requested
        WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = movement.chain_asset_id
       OFFSET 0) AS requested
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
 WHERE movement.amount > 0 AND requested.blockchain_id = deposit.blockchain_id
   AND payment.state NOT IN ('detected', 'confirming') AND NOT judged.own
UNION ALL
SELECT deposit.wallet_id::text || ':' || asset.id::text || ':' || payment.id::text,
       deposit.id, deposit.external_id, deposit.address,
       payment.blockchain_id, asset.id, payment.id, payment.tx_hash,
       coin.symbol::character varying, paid.amount,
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
              SELECT requested.blockchain_id FROM public.deposit_wallet_accepted_assets AS requested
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
 WHERE payment.state IN ('detected', 'confirming');

COMMIT;
