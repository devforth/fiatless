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

-- Rollback: the capability column and version 33's two triggers come back, the policy row's flag goes. The evidence
-- guard is the previous head's.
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

DROP TRIGGER chain_sweep_policies_owe_switched_deposit_credits ON public.chain_sweep_policies;
DROP TRIGGER chain_sweep_policies_stamp ON public.chain_sweep_policies;
DROP FUNCTION public.stamp_chain_sweep_policy_change();

CREATE OR REPLACE FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[])
 RETURNS void
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
 SET jit TO 'off'
 SET enable_seqscan TO 'off'
AS $function$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.chain_effect_id = ANY (effect_ids);
    INSERT INTO public.unswept_deposit_credits (
        chain_effect_id, chain_asset_id, deposit_wallet_id, confirmed_at, credited_at)
    SELECT credit.id, credit.chain_asset_id, deposit.id, chain_tx.confirmed_at, credit.created_at
      FROM unnest(effect_ids) AS owed(id)
     CROSS JOIN LATERAL (
           SELECT credit.id, credit.blockchain_id, credit.chain_asset_id, credit.wallet_id, credit.event_id,
                  credit.created_at
             FROM public.chain_effects AS credit
            WHERE credit.id = owed.id AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta'
              AND credit.amount > 0
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT deposit.id FROM public.deposit_wallets AS deposit WHERE deposit.wallet_id = credit.wallet_id
           OFFSET 0) AS deposit
     -- Each by its key alone (OFFSET 0): stale statistics otherwise read every confirmed transaction of the network,
     -- or every event of it, once per credit.
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.finality
             FROM public.chain_events AS event WHERE event.id = credit.event_id
           OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT chain_tx.blockchain_id, chain_tx.state, chain_tx.confirmed_at
             FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
           OFFSET 0) AS chain_tx
     WHERE event.blockchain_id = credit.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
       AND EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy WHERE policy.chain_asset_id = credit.chain_asset_id)
       -- The wallet's sweeps after the credit by their index alone: as an anti-join, a plan sized for thousands of
       -- credits read every sweep of every wallet once per credit.
       AND NOT EXISTS (
           SELECT 1
             FROM (SELECT sweep.status FROM public.withdrawals AS sweep
                    WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
                      AND sweep.kind = 'sweep' AND sweep.created_at > chain_tx.confirmed_at
                   OFFSET 0) AS sweep
            WHERE sweep.status = 'confirmed')
       AND NOT EXISTS (
           SELECT 1 FROM public.sweep_verdicts AS verdict
            WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
              AND verdict.verdict IN ('zero_balance', 'below_threshold') AND verdict.decided_at > chain_tx.confirmed_at)
    ON CONFLICT (chain_effect_id) DO NOTHING;
END;
$function$;

-- The capability comes back where version 188 had it, every row kept: an active asset carries it where its row is
-- enabled. Before this version an off deleted the row and a quarantine took it, so rows that are off or on an inactive
-- asset go; a person's off stays a decline. The table is made again as 188 made it, since ADD COLUMN would put
-- sweep_enabled last, and its rows come back through a temporary table; the cascade takes the two views over it and the
-- two keys to it, made again below.
DELETE FROM public.chain_sweep_policies AS policy
 WHERE NOT policy.enabled
    OR NOT EXISTS (SELECT 1 FROM public.chain_asset_states AS state
                    WHERE state.chain_asset_id = policy.chain_asset_id AND state.blockchain_id = policy.blockchain_id
                      AND state.state = 'active');
CREATE TEMPORARY TABLE chain_asset_states_kept ON COMMIT DROP AS
SELECT state.chain_asset_id, state.blockchain_id, state.state, state.reason_code, state.deposit_enabled,
       state.withdraw_enabled,
       state.state = 'active' AND EXISTS (
           SELECT 1 FROM public.chain_sweep_policies AS policy
            WHERE policy.chain_asset_id = state.chain_asset_id AND policy.blockchain_id = state.blockchain_id)
           AS sweep_enabled,
       state.allowlist_revision, state.verified_position, state.verified_block_hash, state.verification,
       state.created_at, state.updated_at
  FROM public.chain_asset_states AS state;

DROP TABLE public.chain_asset_states CASCADE;

CREATE TABLE public.chain_asset_states (
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    state character varying(32) NOT NULL,
    reason_code character varying(100),
    deposit_enabled boolean DEFAULT false NOT NULL,
    withdraw_enabled boolean DEFAULT false NOT NULL,
    sweep_enabled boolean DEFAULT false NOT NULL,
    allowlist_revision bigint NOT NULL,
    verified_position bigint,
    verified_block_hash text,
    verification jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_asset_states_allowlist_revision_check CHECK ((allowlist_revision > 0)),
    CONSTRAINT chain_asset_states_check CHECK ((updated_at >= created_at)),
    CONSTRAINT chain_asset_states_state_check CHECK (((state)::text = ANY (ARRAY[('pending_validation'::character varying)::text, ('pending_backfill'::character varying)::text, ('active'::character varying)::text, ('quarantined'::character varying)::text, ('rejected'::character varying)::text]))),
    CONSTRAINT chain_asset_states_verification_check CHECK ((jsonb_typeof(verification) = 'object'::text)),
    CONSTRAINT chain_asset_states_verified_position_check CHECK ((verified_position >= 0)),
    CONSTRAINT ck_chain_asset_states_capabilities CHECK ((((state)::text = 'active'::text) OR ((NOT deposit_enabled) AND (NOT withdraw_enabled) AND (NOT sweep_enabled)))),
    CONSTRAINT ck_chain_asset_states_hash CHECK (((verified_block_hash IS NULL) OR (btrim(verified_block_hash) <> ''::text))),
    CONSTRAINT ck_chain_asset_states_reason CHECK (((((state)::text = 'active'::text) AND (reason_code IS NULL)) OR (((state)::text <> 'active'::text) AND (reason_code IS NOT NULL) AND (btrim((reason_code)::text) <> ''::text)))),
    CONSTRAINT ck_chain_asset_states_verification CHECK ((((state)::text <> 'active'::text) OR (verified_position IS NOT NULL)))
);

ALTER TABLE public.chain_asset_states OWNER TO fiatless_schema_owner;

INSERT INTO public.chain_asset_states (
    chain_asset_id, blockchain_id, state, reason_code, deposit_enabled, withdraw_enabled, sweep_enabled,
    allowlist_revision, verified_position, verified_block_hash, verification, created_at, updated_at)
SELECT chain_asset_id, blockchain_id, state, reason_code, deposit_enabled, withdraw_enabled, sweep_enabled,
       allowlist_revision, verified_position, verified_block_hash, verification, created_at, updated_at
  FROM chain_asset_states_kept;

ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT chain_asset_states_pkey PRIMARY KEY (chain_asset_id);
ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT uq_chain_asset_states_asset_blockchain UNIQUE (chain_asset_id, blockchain_id);
CREATE INDEX idx_chain_asset_states_listing ON public.chain_asset_states USING btree (blockchain_id, state, created_at DESC, chain_asset_id DESC);
ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT fk_chain_asset_states_allowlist FOREIGN KEY (blockchain_id, allowlist_revision) REFERENCES public.asset_allowlist_revisions(blockchain_id, revision) ON DELETE RESTRICT;
ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT fk_chain_asset_states_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.chain_sweep_declines
    ADD CONSTRAINT chain_sweep_declines_asset_fkey FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_asset_states(chain_asset_id, blockchain_id);
ALTER TABLE ONLY public.chain_sweep_policies
    ADD CONSTRAINT chain_sweep_policies_asset_fkey FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_asset_states(chain_asset_id, blockchain_id);

CREATE TRIGGER chain_asset_states_console_notify AFTER INSERT OR UPDATE ON public.chain_asset_states FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_asset_states TO fiatless_runtime;

-- Version 162's view and version 187's, as they were.
CREATE VIEW public.chain_asset_deployments AS
SELECT asset.id AS chain_asset_id, asset.coin_id, asset.blockchain_id, asset.standard, asset.decimals, asset.identity,
       state.state, state.deposit_enabled, state.withdraw_enabled, state.sweep_enabled
  FROM public.chain_assets AS asset
  JOIN public.chain_asset_states AS state
    ON state.chain_asset_id = asset.id AND state.blockchain_id = asset.blockchain_id;

ALTER VIEW public.chain_asset_deployments OWNER TO fiatless_schema_owner;

GRANT SELECT ON TABLE public.chain_asset_deployments TO fiatless_admin;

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

-- The cascade took version 187's customer_payments too, which reads the view above; made again as it was.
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

GRANT SELECT ON TABLE public.customer_payments TO fiatless_admin;

-- Version 177's text.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_asset_and_amount()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    configured_model VARCHAR(32);
    configured_decimals INTEGER;
    configured_revision BIGINT;
    configured_state VARCHAR(32);
    configured_withdraw BOOLEAN;
    integer_part TEXT;
    fraction_part TEXT;
    significant_digits TEXT;
    first_nonzero INTEGER;
    adjusted_exponent INTEGER;
BEGIN
    SELECT asset.amount_model,
           asset.decimals,
           state.allowlist_revision,
           state.state,
           -- A sweep moves an asset its policy sweeps; a payout or a gas top-up one the treasury pays out.
           CASE WHEN NEW.kind = 'sweep' THEN state.sweep_enabled ELSE state.withdraw_enabled END
      INTO configured_model,
           configured_decimals,
           configured_revision,
           configured_state,
           configured_withdraw
      FROM chain_assets asset
      JOIN chain_asset_states state
        ON state.chain_asset_id = asset.id
       AND state.blockchain_id = asset.blockchain_id
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal asset does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_withdraw THEN
        RAISE EXCEPTION 'withdrawal asset is not active for withdrawals'
            USING ERRCODE = '23514';
    END IF;
    IF configured_revision IS DISTINCT FROM NEW.allowlist_revision THEN
        RAISE EXCEPTION 'withdrawal allowlist revision is stale'
            USING ERRCODE = '23514';
    END IF;

    IF configured_model = 'atomic_integer' THEN
        IF trunc(NEW.amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM NEW.amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'withdrawal amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSIF configured_model = 'xrpl_decimal' THEN
        integer_part := split_part(NEW.raw_amount, '.', 1);
        fraction_part := CASE
            WHEN strpos(NEW.raw_amount, '.') > 0 THEN split_part(NEW.raw_amount, '.', 2)
            ELSE ''
        END;
        significant_digits := regexp_replace(
            rtrim(integer_part || fraction_part, '0'), '^0+', ''
        );
        IF length(significant_digits) = 0 OR length(significant_digits) > 16 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical significant-digit range'
                USING ERRCODE = '23514';
        END IF;

        integer_part := ltrim(integer_part, '0');
        IF integer_part <> '' THEN
            adjusted_exponent := length(integer_part) - 1;
        ELSE
            first_nonzero := strpos(fraction_part, substr(significant_digits, 1, 1));
            adjusted_exponent := -first_nonzero;
        END IF;
        IF adjusted_exponent < -81 OR adjusted_exponent > 95 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical exponent range'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported withdrawal amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

-- Version 33's two triggers, as it wrote them.
CREATE FUNCTION public.validate_chain_sweep_policy() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    asset_state VARCHAR(32);
    asset_sweepable BOOLEAN;
BEGIN
    SELECT state, sweep_enabled
      INTO asset_state, asset_sweepable
      FROM chain_asset_states
     WHERE chain_asset_id = NEW.chain_asset_id
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION
            'sweep policy names an asset that is not on this network'
            USING ERRCODE = '23503';
    END IF;
    IF asset_state <> 'active' THEN
        RAISE EXCEPTION
            'sweep policy requires an active asset, not one that is %', asset_state
            USING ERRCODE = '23514';
    END IF;
    IF NOT asset_sweepable THEN
        RAISE EXCEPTION
            'sweep policy requires the asset to carry the sweep capability; '
            'grant it in the same transaction'
            USING ERRCODE = '23514';
    END IF;
    NEW.updated_at := clock_timestamp();
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.validate_chain_sweep_policy() OWNER TO fiatless_schema_owner;

CREATE TRIGGER chain_sweep_policies_validate
    BEFORE INSERT OR UPDATE ON public.chain_sweep_policies
    FOR EACH ROW EXECUTE FUNCTION public.validate_chain_sweep_policy();

CREATE FUNCTION public.protect_sweep_capability_with_policy() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT (OLD.sweep_enabled AND NOT NEW.sweep_enabled) THEN
        RETURN NEW;
    END IF;

    IF NEW.state <> 'active' THEN
        DELETE FROM chain_sweep_policies
         WHERE chain_asset_id = OLD.chain_asset_id
           AND blockchain_id = OLD.blockchain_id;
        RETURN NEW;
    END IF;

    IF EXISTS (
        SELECT 1 FROM chain_sweep_policies
         WHERE chain_asset_id = OLD.chain_asset_id
           AND blockchain_id = OLD.blockchain_id) THEN
        RAISE EXCEPTION
            'the sweep capability cannot be withdrawn while a sweep policy '
            'still names this asset; delete the policy in the same transaction'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.protect_sweep_capability_with_policy() OWNER TO fiatless_schema_owner;

CREATE TRIGGER chain_asset_states_sweep_policy_guard
    BEFORE UPDATE OF sweep_enabled, state ON public.chain_asset_states
    FOR EACH ROW EXECUTE FUNCTION public.protect_sweep_capability_with_policy();

ALTER TABLE public.chain_sweep_policies DROP COLUMN enabled;

COMMIT;
