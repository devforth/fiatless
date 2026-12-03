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


-- Rollback: version 197's catalog. A dropped column comes back last in its table, as ADD COLUMN puts it, filled for
-- rows a test's rollback keeps from what stayed: the evidence guard, the previous head's, refuses any other. Each fill
-- runs with its table's own triggers off: no guard, notice or outbox should see it.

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
        ELSIF relation = 'payout_approval_settings' THEN
            -- Configuration, not evidence: the rollback of the migration that made it drops it with its table.
            occupied := FALSE;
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

ALTER TABLE public.admin_users ADD COLUMN updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL;

ALTER TABLE public.recovery_outflow_decisions ADD COLUMN decided_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL;
ALTER TABLE public.recovery_nonce_readings ADD COLUMN read_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL;
ALTER TABLE public.recovery_index_floors ADD COLUMN set_at timestamp with time zone DEFAULT clock_timestamp() NOT NULL;
GRANT UPDATE (set_at) ON TABLE public.recovery_index_floors TO fiatless_runtime;
ALTER TABLE public.recovery_holds
    DROP CONSTRAINT ck_recovery_holds_acceptance,
    ADD COLUMN accepted_by text,
    ADD COLUMN accept_reason text,
    ADD COLUMN accept_audit_event_id uuid;
ALTER TABLE public.recovery_holds DISABLE TRIGGER USER;
UPDATE public.recovery_holds AS hold
   SET accepted_by = audit.actor_id, accept_reason = audit.metadata ->> 'reason', accept_audit_event_id = audit.id
  FROM public.audit_events AS audit
 WHERE hold.accepted_at IS NOT NULL AND audit.action = 'recovery.accepted' AND audit.target_type = 'recovery_hold'
   AND audit.target_id = hold.id::text;
ALTER TABLE public.recovery_holds ENABLE TRIGGER USER;
ALTER TABLE public.recovery_holds
    ADD CONSTRAINT recovery_holds_accept_audit_event_id_fkey FOREIGN KEY (accept_audit_event_id) REFERENCES public.audit_events(id),
    ADD CONSTRAINT ck_recovery_holds_acceptance CHECK ((((accepted_at IS NULL) AND (accepted_by IS NULL) AND (accept_reason IS NULL) AND (accept_audit_event_id IS NULL)) OR ((accepted_at IS NOT NULL) AND (btrim(accepted_by) <> ''::text) AND (btrim(accept_reason) <> ''::text) AND (accept_audit_event_id IS NOT NULL))));
GRANT UPDATE (accepted_by, accept_reason, accept_audit_event_id) ON TABLE public.recovery_holds TO fiatless_runtime;

ALTER TABLE public.evm_nonce_gap_fills
    DROP CONSTRAINT ck_evm_nonce_gap_fills_lifecycle,
    ADD COLUMN signed_at timestamp with time zone;
ALTER TABLE public.evm_nonce_gap_fills DISABLE TRIGGER USER;
UPDATE public.evm_nonce_gap_fills SET signed_at = updated_at WHERE status IN ('signed', 'filled');
ALTER TABLE public.evm_nonce_gap_fills ENABLE TRIGGER USER;
ALTER TABLE public.evm_nonce_gap_fills
    ADD CONSTRAINT ck_evm_nonce_gap_fills_lifecycle CHECK ((((status = 'requested'::text) AND (refusal_code IS NULL) AND (tx_hash IS NULL) AND (signed_transaction_bytes IS NULL) AND (signed_at IS NULL)) OR ((status = ANY (ARRAY['signed'::text, 'filled'::text])) AND (refusal_code IS NULL) AND (tx_hash IS NOT NULL) AND (tx_hash ~ '^0x[0-9a-f]{64}$'::text) AND (signed_transaction_bytes IS NOT NULL) AND (signed_at IS NOT NULL)) OR ((status = 'refused'::text) AND (refusal_code IS NOT NULL) AND (refusal_code ~ '^[a-z][a-z_]{0,99}$'::text) AND (tx_hash IS NULL) AND (signed_transaction_bytes IS NULL) AND (signed_at IS NULL))));
GRANT UPDATE (signed_at) ON TABLE public.evm_nonce_gap_fills TO fiatless_runtime;
CREATE OR REPLACE FUNCTION public.guard_evm_nonce_gap_fill()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'a nonce gap fill is evidence and is never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF (NEW.id, NEW.blockchain_id, NEW.address, NEW.nonce, NEW.withdrawal_id, NEW.requested_by, NEW.reason,
            NEW.audit_event_id, NEW.created_at)
           IS DISTINCT FROM
           (OLD.id, OLD.blockchain_id, OLD.address, OLD.nonce, OLD.withdrawal_id, OLD.requested_by, OLD.reason,
            OLD.audit_event_id, OLD.created_at) OR
           (OLD.status <> 'requested' AND (NEW.tx_hash, NEW.signed_transaction_bytes, NEW.signed_at)
               IS DISTINCT FROM (OLD.tx_hash, OLD.signed_transaction_bytes, OLD.signed_at)) OR
           (OLD.status IN ('filled', 'refused') AND NEW IS DISTINCT FROM OLD) THEN
            RAISE EXCEPTION 'a nonce gap fill changes only its status, once signed never its bytes'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
            (OLD.status = 'requested' AND NEW.status IN ('signed', 'refused')) OR
            (OLD.status = 'signed' AND NEW.status = 'filled')) THEN
            RAISE EXCEPTION 'invalid nonce gap fill transition % -> %', OLD.status, NEW.status
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF (TG_OP = 'INSERT' OR (NEW.status = 'signed' AND OLD.status = 'requested')) AND (
        NOT EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS waiting
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = waiting.id AND intent.withdrawal_id = waiting.withdrawal_id
             WHERE waiting.withdrawal_id = NEW.withdrawal_id
               AND waiting.blockchain_id = NEW.blockchain_id
               AND waiting.address = NEW.address
               AND waiting.nonce > NEW.nonce
               AND waiting.status IN ('broadcast', 'reconciliation_required')) OR
        EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS ours
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = ours.id AND intent.withdrawal_id = ours.withdrawal_id
             WHERE ours.blockchain_id = NEW.blockchain_id AND ours.address = NEW.address
               AND ours.nonce = NEW.nonce)) THEN
        RAISE EXCEPTION 'a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

DROP INDEX public.uq_chain_blocks_canonical_position;
ALTER TABLE public.chain_blocks
    DROP CONSTRAINT chain_blocks_status_check,
    DROP CONSTRAINT ck_chain_blocks_hash,
    ALTER COLUMN block_hash DROP NOT NULL,
    ALTER COLUMN parent_hash DROP NOT NULL,
    ALTER COLUMN block_time DROP NOT NULL,
    ADD COLUMN finality character varying(16);
ALTER TABLE public.chain_blocks DISABLE TRIGGER USER;
UPDATE public.chain_blocks SET finality = 'provisional';
ALTER TABLE public.chain_blocks ENABLE TRIGGER USER;
ALTER TABLE public.chain_blocks
    ALTER COLUMN finality SET NOT NULL,
    ADD CONSTRAINT chain_blocks_finality_check CHECK (((finality)::text = ANY (ARRAY[('provisional'::character varying)::text, ('confirmed'::character varying)::text, ('finalized'::character varying)::text]))),
    ADD CONSTRAINT chain_blocks_status_check CHECK (((status)::text = ANY (ARRAY[('observed'::character varying)::text, ('canonical'::character varying)::text, ('orphaned'::character varying)::text, ('skipped'::character varying)::text]))),
    ADD CONSTRAINT ck_chain_blocks_hash CHECK (((((status)::text = 'skipped'::text) AND (block_hash IS NULL)) OR (((status)::text <> 'skipped'::text) AND (block_hash IS NOT NULL) AND (btrim(block_hash) <> ''::text))));
CREATE UNIQUE INDEX uq_chain_blocks_canonical_position ON public.chain_blocks USING btree (blockchain_id, "position") WHERE ((status)::text = ANY (ARRAY[('canonical'::character varying)::text, ('skipped'::character varying)::text]));
CREATE UNIQUE INDEX uq_chain_blocks_skipped_identity ON public.chain_blocks USING btree (blockchain_id, "position") WHERE (block_hash IS NULL);

DROP VIEW public.customer_payments;
DROP VIEW public.wallet_transactions;
ALTER TABLE public.confirmation_policies
    DROP CONSTRAINT ck_confirmation_policies_configuration,
    ALTER COLUMN required_confirmation_count DROP NOT NULL,
    ADD COLUMN mode character varying(32),
    ADD COLUMN target_phase character varying(32);
ALTER TABLE public.confirmation_policies DISABLE TRIGGER USER;
UPDATE public.confirmation_policies SET mode = 'count';
ALTER TABLE public.confirmation_policies ENABLE TRIGGER USER;
ALTER TABLE public.confirmation_policies
    ALTER COLUMN mode SET NOT NULL,
    ADD CONSTRAINT ck_confirmation_policies_configuration CHECK (((((mode)::text = 'count'::text) AND (required_confirmation_count IS NOT NULL) AND (required_confirmation_count > 0) AND (target_phase IS NULL)) OR (((mode)::text = 'safe_tag'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'safe'::text)) OR (((mode)::text = 'finalized_tag'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'finalized'::text)) OR (((mode)::text = 'commitment'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('finalized'::character varying)::text]))) OR (((mode)::text = 'validated'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'validated'::text)))),
    ADD CONSTRAINT confirmation_policies_mode_check CHECK (((mode)::text = ANY (ARRAY[('count'::character varying)::text, ('safe_tag'::character varying)::text, ('finalized_tag'::character varying)::text, ('commitment'::character varying)::text, ('validated'::character varying)::text])));
ALTER TABLE public.chain_transactions
    DROP CONSTRAINT ck_chain_transactions_calculation_shape,
    DROP CONSTRAINT ck_chain_transactions_confirmation_state,
    DROP CONSTRAINT ck_chain_transactions_snapshot,
    ALTER COLUMN required_confirmation_count DROP NOT NULL,
    ALTER COLUMN current_confirmation_count DROP NOT NULL,
    ADD COLUMN confirmation_mode character varying(32),
    ADD COLUMN target_phase character varying(32),
    ADD COLUMN current_phase character varying(32);
ALTER TABLE public.chain_transactions DISABLE TRIGGER USER;
UPDATE public.chain_transactions SET confirmation_mode = 'count';
ALTER TABLE public.chain_transactions ENABLE TRIGGER USER;
ALTER TABLE public.chain_transactions
    ALTER COLUMN confirmation_mode SET NOT NULL,
    ADD CONSTRAINT chain_transactions_confirmation_mode_check CHECK (((confirmation_mode)::text = ANY (ARRAY[('count'::character varying)::text, ('safe_tag'::character varying)::text, ('finalized_tag'::character varying)::text, ('commitment'::character varying)::text, ('validated'::character varying)::text]))),
    ADD CONSTRAINT ck_chain_transactions_calculation_shape CHECK (((((confirmation_mode)::text = 'count'::text) AND (current_confirmation_count IS NOT NULL) AND (current_confirmation_count >= 0) AND (remaining_confirmation_count IS NOT NULL) AND (remaining_confirmation_count >= 0) AND (progress_percent IS NOT NULL) AND ((progress_percent >= 0) AND (progress_percent <= 100)) AND (current_phase IS NULL) AND (((current_confirmation_count < required_confirmation_count) AND (remaining_confirmation_count = (required_confirmation_count - current_confirmation_count))) OR ((current_confirmation_count >= required_confirmation_count) AND (remaining_confirmation_count = 0))) AND ((progress_percent)::numeric = LEAST((100)::numeric, floor((((current_confirmation_count)::numeric * (100)::numeric) / (NULLIF(required_confirmation_count, 0))::numeric)))) AND ((((state)::text = 'reverted'::text) AND (required_position IS NULL)) OR (((state)::text <> 'reverted'::text) AND (((inclusion_position IS NULL) AND (required_position IS NULL)) OR ((inclusion_position IS NOT NULL) AND (required_position = ((inclusion_position + required_confirmation_count) - 1))))))) OR (((confirmation_mode)::text <> 'count'::text) AND (current_confirmation_count IS NULL) AND (remaining_confirmation_count IS NULL) AND (progress_percent IS NULL) AND (required_position IS NULL) AND (current_phase IS NOT NULL) AND ((((confirmation_mode)::text = ANY (ARRAY[('safe_tag'::character varying)::text, ('finalized_tag'::character varying)::text])) AND ((current_phase)::text = ANY (ARRAY[('pending'::character varying)::text, ('included'::character varying)::text, ('safe'::character varying)::text, ('finalized'::character varying)::text]))) OR (((confirmation_mode)::text = 'commitment'::text) AND ((current_phase)::text = ANY (ARRAY[('pending'::character varying)::text, ('processed'::character varying)::text, ('confirmed'::character varying)::text, ('finalized'::character varying)::text]))) OR (((confirmation_mode)::text = 'validated'::text) AND ((current_phase)::text = ANY (ARRAY[('pending_validation'::character varying)::text, ('validated'::character varying)::text]))))))),
    ADD CONSTRAINT ck_chain_transactions_confirmation_state CHECK (((((confirmation_mode)::text = 'count'::text) AND ((((state)::text = ANY (ARRAY[('detected'::character varying)::text, ('reverted'::character varying)::text])) AND (current_confirmation_count = 0)) OR (((state)::text = 'confirming'::text) AND (current_confirmation_count > 0) AND (current_confirmation_count < required_confirmation_count)) OR (((state)::text = 'confirmed'::text) AND (current_confirmation_count >= required_confirmation_count)))) OR (((confirmation_mode)::text <> 'count'::text) AND (((state)::text = 'reverted'::text) OR (((state)::text = 'detected'::text) AND ((((confirmation_mode)::text = ANY (ARRAY[('safe_tag'::character varying)::text, ('finalized_tag'::character varying)::text, ('commitment'::character varying)::text])) AND ((current_phase)::text = 'pending'::text)) OR (((confirmation_mode)::text = 'validated'::text) AND ((current_phase)::text = 'pending_validation'::text)))) OR (((state)::text = 'confirming'::text) AND ((((confirmation_mode)::text = 'safe_tag'::text) AND ((current_phase)::text = 'included'::text)) OR (((confirmation_mode)::text = 'finalized_tag'::text) AND ((current_phase)::text = ANY (ARRAY[('included'::character varying)::text, ('safe'::character varying)::text]))) OR (((confirmation_mode)::text = 'commitment'::text) AND ((((target_phase)::text = 'confirmed'::text) AND ((current_phase)::text = 'processed'::text)) OR (((target_phase)::text = 'finalized'::text) AND ((current_phase)::text = ANY (ARRAY[('processed'::character varying)::text, ('confirmed'::character varying)::text]))))))) OR (((state)::text = 'confirmed'::text) AND ((((confirmation_mode)::text = 'safe_tag'::text) AND ((current_phase)::text = ANY (ARRAY[('safe'::character varying)::text, ('finalized'::character varying)::text]))) OR (((confirmation_mode)::text = 'finalized_tag'::text) AND ((current_phase)::text = 'finalized'::text)) OR (((confirmation_mode)::text = 'commitment'::text) AND ((((target_phase)::text = 'confirmed'::text) AND ((current_phase)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('finalized'::character varying)::text]))) OR (((target_phase)::text = 'finalized'::text) AND ((current_phase)::text = 'finalized'::text)))) OR (((confirmation_mode)::text = 'validated'::text) AND ((current_phase)::text = 'validated'::text)))))))),
    ADD CONSTRAINT ck_chain_transactions_snapshot CHECK (((((confirmation_mode)::text = 'count'::text) AND (required_confirmation_count IS NOT NULL) AND (required_confirmation_count > 0) AND (target_phase IS NULL)) OR (((confirmation_mode)::text = 'safe_tag'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'safe'::text)) OR (((confirmation_mode)::text = 'finalized_tag'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'finalized'::text)) OR (((confirmation_mode)::text = 'commitment'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('finalized'::character varying)::text]))) OR (((confirmation_mode)::text = 'validated'::text) AND (required_confirmation_count IS NULL) AND ((target_phase)::text = 'validated'::text))));
DROP TRIGGER chain_transactions_console_notify_update ON public.chain_transactions;
CREATE TRIGGER chain_transactions_console_notify_update
    AFTER UPDATE OF state, current_confirmation_count, remaining_confirmation_count, progress_percent,
                    current_phase, scanner_stale, sender_address, recipient_address, fee, confirmed_at
    ON public.chain_transactions
    FOR EACH ROW
    WHEN ((OLD.state, OLD.current_confirmation_count, OLD.remaining_confirmation_count,
           OLD.progress_percent, OLD.current_phase, OLD.scanner_stale, OLD.sender_address,
           OLD.recipient_address, OLD.fee, OLD.confirmed_at)
          IS DISTINCT FROM
          (NEW.state, NEW.current_confirmation_count, NEW.remaining_confirmation_count,
           NEW.progress_percent, NEW.current_phase, NEW.scanner_stale, NEW.sender_address,
           NEW.recipient_address, NEW.fee, NEW.confirmed_at))
    EXECUTE FUNCTION public.notify_console_change();
CREATE OR REPLACE FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid)
 RETURNS bigint
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog', 'public'
AS $function$
    SELECT CASE policy.mode
               WHEN 'count' THEN checkpoint.next_position - policy.required_confirmation_count
               WHEN 'safe_tag' THEN checkpoint.safe_position
               WHEN 'finalized_tag' THEN checkpoint.finalized_position
           END
      FROM public.chain_sync_checkpoints AS checkpoint
      JOIN public.confirmation_policy_heads AS head
        ON head.blockchain_id = checkpoint.blockchain_id
      JOIN public.confirmation_policies AS policy
        ON policy.id = head.policy_id
       AND policy.version = head.policy_version
       AND policy.blockchain_id = head.blockchain_id
     WHERE checkpoint.blockchain_id = checked_blockchain_id
       AND checkpoint.stream = 'live:evm:canonical:v1'
       AND checkpoint.halted_at IS NULL
       AND checkpoint.scanner_stale IS FALSE
       AND checkpoint.last_error IS NULL;
$function$;
CREATE OR REPLACE FUNCTION public.validate_chain_transaction_snapshot()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    policy_mode VARCHAR(32);
    policy_required BIGINT;
    policy_target VARCHAR(32);
    block_position BIGINT;
    block_status VARCHAR(16);
    canonical_block_hash TEXT;
BEGIN
    IF TG_OP = 'UPDATE' AND (
        NEW.id IS DISTINCT FROM OLD.id OR
        NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
        NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
        NEW.effective_policy_id IS DISTINCT FROM OLD.effective_policy_id OR
        NEW.effective_policy_version IS DISTINCT FROM OLD.effective_policy_version OR
        NEW.confirmation_mode IS DISTINCT FROM OLD.confirmation_mode OR
        NEW.required_confirmation_count IS DISTINCT FROM OLD.required_confirmation_count OR
        NEW.target_phase IS DISTINCT FROM OLD.target_phase OR
        NEW.created_at IS DISTINCT FROM OLD.created_at
    ) THEN
        RAISE EXCEPTION 'chain transaction identity and confirmation policy snapshot are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT mode, required_confirmation_count, target_phase
      INTO policy_mode, policy_required, policy_target
      FROM confirmation_policies
     WHERE id = NEW.effective_policy_id
       AND version = NEW.effective_policy_version
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'confirmation policy version does not belong to transaction blockchain'
            USING ERRCODE = '23503';
    END IF;

    IF NEW.confirmation_mode IS DISTINCT FROM policy_mode OR
       NEW.required_confirmation_count IS DISTINCT FROM policy_required OR
       NEW.target_phase IS DISTINCT FROM policy_target THEN
        RAISE EXCEPTION 'chain transaction confirmation snapshot differs from effective policy version'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.inclusion_block_id IS NOT NULL THEN
        SELECT position, status, block_hash
          INTO block_position, block_status, canonical_block_hash
          FROM chain_blocks
         WHERE id = NEW.inclusion_block_id
           AND blockchain_id = NEW.blockchain_id;

        IF NOT FOUND THEN
            RAISE EXCEPTION 'inclusion block does not belong to transaction blockchain'
                USING ERRCODE = '23503';
        END IF;
        IF block_status = 'skipped' OR
           block_position IS DISTINCT FROM NEW.inclusion_position OR
           canonical_block_hash IS DISTINCT FROM NEW.inclusion_block_hash THEN
            RAISE EXCEPTION 'inclusion block is skipped or its position/hash differs from transaction inclusion'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.state IN ('confirming', 'confirmed') AND block_status <> 'canonical' THEN
            RAISE EXCEPTION 'confirming or confirmed transaction must reference a canonical inclusion block'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    RETURN NEW;
END;
$function$;
CREATE VIEW public.wallet_transactions AS
SELECT
    movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
    movement.wallet_id,
    movement.chain_asset_id,
    movement.chain_transaction_id,
    movement.blockchain_id,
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
    coin.symbol::character varying AS symbol,
    movement.amount            AS wallet_amount,
    movement.event_time,
    movement.block_position
  FROM public.wallet_movements AS movement
 CROSS JOIN LATERAL (
       SELECT chain_tx.tx_hash, chain_tx.state, chain_tx.current_confirmation_count,
              chain_tx.required_confirmation_count, chain_tx.remaining_confirmation_count, chain_tx.progress_percent,
              chain_tx.confirmation_mode, chain_tx.current_phase, chain_tx.target_phase, chain_tx.scanner_stale,
              chain_tx.sender_address, chain_tx.recipient_address, chain_tx.fee, chain_tx.confirmed_at
         FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = movement.chain_transaction_id
       OFFSET 0) AS chain_tx
  JOIN public.chain_assets AS asset ON asset.id = movement.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id;
GRANT SELECT ON TABLE public.wallet_transactions TO fiatless_admin;
CREATE VIEW public.customer_payments AS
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

ALTER TABLE public.withdrawals
    DROP CONSTRAINT ck_withdrawals_public_failure,
    ADD COLUMN failure_retryable boolean,
    ADD COLUMN destination_memo text;
ALTER TABLE public.withdrawals DISABLE TRIGGER USER;
UPDATE public.withdrawals SET failure_retryable = false WHERE status = 'failed';
ALTER TABLE public.withdrawals ENABLE TRIGGER USER;
ALTER TABLE public.withdrawals
    ADD CONSTRAINT ck_withdrawals_public_failure CHECK (((((status)::text = 'failed'::text) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text) AND (failure_message IS NOT NULL) AND (btrim(failure_message) <> ''::text) AND (failure_retryable IS NOT NULL)) OR (((status)::text <> 'failed'::text) AND (failure_code IS NULL) AND (failure_message IS NULL) AND (failure_retryable IS NULL)))),
    ADD CONSTRAINT withdrawals_destination_memo_check CHECK (((destination_memo IS NULL) OR (btrim(destination_memo) <> ''::text)));
CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_wallet_id IS DISTINCT FROM OLD.source_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.max_fee_atomic IS DISTINCT FROM OLD.max_fee_atomic OR
       NEW.after_withdrawal_id IS DISTINCT FROM OLD.after_withdrawal_id OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW.status IN ('confirmed', 'failed') AND
       NEW.status <> OLD.status AND
       (NEW.status = 'confirmed' OR NEW.failure_code IN ('protocol_execution_failed', 'failed_by_operator')) THEN
        unchanged := NEW;
        unchanged.status := OLD.status;
        unchanged.failure_code := OLD.failure_code;
        unchanged.failure_message := OLD.failure_message;
        unchanged.failure_retryable := OLD.failure_retryable;
        unchanged.completed_at := OLD.completed_at;
        unchanged.updated_at := OLD.updated_at;
        outcome_changed := unchanged IS NOT DISTINCT FROM OLD AND (EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_cases AS reorg
              JOIN public.chain_transactions AS landed
                ON landed.id = reorg.chain_transaction_id
               AND landed.blockchain_id = reorg.blockchain_id
             WHERE reorg.withdrawal_id = OLD.id
               AND reorg.status IN ('open', 'reappeared')
               AND landed.state = 'confirmed'
               AND NEW.failure_code IS DISTINCT FROM 'failed_by_operator'
               AND public.withdrawal_transaction_outcome(OLD.id, landed.id) = (NEW.status = 'confirmed')) OR (
            -- A confirmed Tron payout a reorg took that can land no more, failed by the reorg case's door.
            NEW.failure_code = 'failed_by_operator' AND
            public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) AND EXISTS (
                SELECT 1
                  FROM public.outbound_canonical_reorg_cases AS reorg
                  JOIN public.chain_transactions AS reverted
                    ON reverted.id = reorg.chain_transaction_id
                   AND reverted.blockchain_id = reorg.blockchain_id
                 WHERE reorg.withdrawal_id = OLD.id
                   AND reorg.status = 'open'
                   AND reorg.former_withdrawal_status = 'confirmed'
                   AND reverted.state = 'reverted')));
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW IS DISTINCT FROM OLD AND
       NOT outcome_changed THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    -- Only its reconciliation case, or proof another transaction took the nonce, ends an EVM payout's live nonce.
    IF OLD.status = 'signing' AND NEW.status IN ('queued', 'failed') AND
       public.evm_payout_holds_a_live_nonce(OLD.id) THEN
        RAISE EXCEPTION 'an EVM payout holding a live nonce cannot leave signing unsent: its reconciliation case ends it'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        -- An operator's approval queues a payout that waited for one; a rejection fails it.
        (OLD.status = 'needs_approval' AND NEW.status IN ('queued', 'failed')) OR
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        -- A reorg took the transaction an unsettled payout was linked to at inclusion: unlinked, it waits as broadcast
        -- for that transaction, or another it signed, to land.
        (OLD.status = 'confirming' AND NEW.status = 'broadcast' AND NEW.chain_transaction_id IS NULL AND EXISTS (
             SELECT 1
               FROM public.chain_transactions AS reverted
              WHERE reverted.id = OLD.chain_transaction_id
                AND reverted.blockchain_id = OLD.blockchain_id
                AND reverted.state = 'reverted')) OR
        -- Version 31: every account-model family proves its own absence. The
        -- three read different sidecars and are exclusive by construction, each
        -- requiring an intent of its own family.
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND (
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.solana_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id))) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted')) OR
        -- And over the confirmed transaction that spent its coins and paid its destination, which the spent-coins door
        -- confirms it on. With none the comparison is NULL, which would leave this whole test NULL and admit anything.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND
         COALESCE(NEW.tx_hash = public.bitcoin_payout_paid_by(OLD.id, OLD.blockchain_id), FALSE)) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

ALTER TABLE public.wallet_meta
    DROP CONSTRAINT ck_wallet_meta_history_result,
    ADD COLUMN history_sync_failure_retryable boolean;
ALTER TABLE public.wallet_meta DISABLE TRIGGER USER;
UPDATE public.wallet_meta SET history_sync_failure_retryable = false WHERE history_sync_status = 'failed';
ALTER TABLE public.wallet_meta ENABLE TRIGGER USER;
ALTER TABLE public.wallet_meta
    ADD CONSTRAINT ck_wallet_meta_history_result CHECK (
        (history_sync_status = 'failed'
            AND history_sync_failure_code IS NOT NULL AND btrim(history_sync_failure_code) <> ''
            AND history_sync_failure_message IS NOT NULL AND btrim(history_sync_failure_message) <> ''
            AND history_sync_failure_retryable IS NOT NULL
            AND history_sync_completed_at IS NULL)
        OR (history_sync_status = 'completed'
            AND history_sync_failure_code IS NULL AND history_sync_failure_message IS NULL
            AND history_sync_failure_retryable IS NULL
            AND history_sync_completed_at IS NOT NULL)
        OR (history_sync_status IN ('pending', 'running')
            AND history_sync_failure_code IS NULL AND history_sync_failure_message IS NULL
            AND history_sync_failure_retryable IS NULL
            AND history_sync_completed_at IS NULL));
ALTER TABLE public.deposit_wallets
    DROP CONSTRAINT deposit_wallets_status_check,
    DROP CONSTRAINT ck_deposit_wallets_allocation,
    DROP CONSTRAINT ck_deposit_wallets_history_result,
    ALTER COLUMN status SET DEFAULT 'queued'::character varying,
    ALTER COLUMN wallet_id DROP NOT NULL,
    ALTER COLUMN address DROP NOT NULL,
    ALTER COLUMN actual_address_type DROP NOT NULL,
    ADD COLUMN requested_address_type character varying(32),
    ADD COLUMN routing_tag bigint,
    ADD COLUMN history_sync_failure_retryable boolean,
    ADD COLUMN attempt_count integer DEFAULT 0 NOT NULL,
    ADD COLUMN max_attempts integer DEFAULT 10 NOT NULL,
    ADD COLUMN next_attempt_at timestamp(6) with time zone,
    ADD COLUMN last_attempt_at timestamp(6) with time zone,
    ADD COLUMN lease_owner character varying(255),
    ADD COLUMN lease_acquired_at timestamp(6) with time zone,
    ADD COLUMN lease_expires_at timestamp(6) with time zone,
    ADD COLUMN last_error text,
    ADD COLUMN last_error_at timestamp(6) with time zone,
    ADD COLUMN failure_code character varying(100),
    ADD COLUMN failure_message text,
    ADD COLUMN failure_retryable boolean,
    ADD COLUMN completed_at timestamp(6) with time zone;
ALTER TABLE public.deposit_wallets DISABLE TRIGGER USER;
UPDATE public.deposit_wallets
   SET requested_address_type = actual_address_type, completed_at = created_at,
       history_sync_failure_retryable = CASE WHEN history_sync_status = 'failed' THEN false END;
ALTER TABLE public.deposit_wallets ENABLE TRIGGER USER;
ALTER TABLE public.deposit_wallets
    ALTER COLUMN next_attempt_at SET DEFAULT CURRENT_TIMESTAMP,
    ALTER COLUMN requested_address_type SET NOT NULL,
    ADD CONSTRAINT ck_deposit_wallets_allocation CHECK (((((status)::text = 'active'::text) AND (wallet_id IS NOT NULL) AND (address IS NOT NULL) AND (btrim(address) <> ''::text) AND (actual_address_type IS NOT NULL) AND (btrim((actual_address_type)::text) <> ''::text) AND (completed_at IS NOT NULL)) OR (((status)::text <> 'active'::text) AND (wallet_id IS NULL) AND (address IS NULL) AND (actual_address_type IS NULL) AND (routing_tag IS NULL)))),
    ADD CONSTRAINT ck_deposit_wallets_attempts CHECK ((attempt_count <= max_attempts)),
    ADD CONSTRAINT ck_deposit_wallets_error CHECK ((((last_error IS NULL) AND (last_error_at IS NULL)) OR ((last_error IS NOT NULL) AND (btrim(last_error) <> ''::text) AND (last_error_at IS NOT NULL)))),
    ADD CONSTRAINT ck_deposit_wallets_history_result CHECK (((((history_sync_status)::text = 'failed'::text) AND (history_sync_failure_code IS NOT NULL) AND (btrim((history_sync_failure_code)::text) <> ''::text) AND (history_sync_failure_message IS NOT NULL) AND (btrim(history_sync_failure_message) <> ''::text) AND (history_sync_failure_retryable IS NOT NULL) AND (history_sync_completed_at IS NULL)) OR (((history_sync_status)::text = 'completed'::text) AND (history_sync_failure_code IS NULL) AND (history_sync_failure_message IS NULL) AND (history_sync_failure_retryable IS NULL) AND (history_sync_completed_at IS NOT NULL)) OR (((history_sync_status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text])) AND (history_sync_failure_code IS NULL) AND (history_sync_failure_message IS NULL) AND (history_sync_failure_retryable IS NULL) AND (history_sync_completed_at IS NULL)))),
    ADD CONSTRAINT ck_deposit_wallets_lease CHECK (((((status)::text = 'allocating'::text) AND (lease_owner IS NOT NULL) AND (btrim((lease_owner)::text) <> ''::text) AND (lease_acquired_at IS NOT NULL) AND (lease_expires_at IS NOT NULL) AND (lease_expires_at > lease_acquired_at)) OR (((status)::text <> 'allocating'::text) AND (lease_owner IS NULL) AND (lease_acquired_at IS NULL) AND (lease_expires_at IS NULL)))),
    ADD CONSTRAINT ck_deposit_wallets_public_failure CHECK (((((status)::text = 'failed'::text) AND (failure_code IS NOT NULL) AND (btrim((failure_code)::text) <> ''::text) AND (failure_message IS NOT NULL) AND (btrim(failure_message) <> ''::text) AND (failure_retryable IS NOT NULL)) OR (((status)::text <> 'failed'::text) AND (failure_code IS NULL) AND (failure_message IS NULL) AND (failure_retryable IS NULL)))),
    ADD CONSTRAINT ck_deposit_wallets_queue CHECK (((((status)::text = 'queued'::text) AND (next_attempt_at IS NOT NULL)) OR (((status)::text <> 'queued'::text) AND (next_attempt_at IS NULL)))),
    ADD CONSTRAINT ck_deposit_wallets_terminal CHECK (((((status)::text = ANY (ARRAY[('active'::character varying)::text, ('failed'::character varying)::text])) AND (completed_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('active'::character varying)::text, ('failed'::character varying)::text])) AND (completed_at IS NULL)))),
    ADD CONSTRAINT deposit_wallets_attempt_count_check CHECK ((attempt_count >= 0)),
    ADD CONSTRAINT deposit_wallets_check CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    ADD CONSTRAINT deposit_wallets_check1 CHECK (((last_error_at IS NULL) OR (last_error_at >= created_at))),
    ADD CONSTRAINT deposit_wallets_check3 CHECK (((completed_at IS NULL) OR (completed_at >= created_at))),
    ADD CONSTRAINT deposit_wallets_max_attempts_check CHECK ((max_attempts > 0)),
    ADD CONSTRAINT deposit_wallets_requested_address_type_check CHECK ((btrim((requested_address_type)::text) <> ''::text)),
    ADD CONSTRAINT deposit_wallets_routing_tag_check CHECK (((routing_tag >= 0) AND (routing_tag <= '4294967295'::bigint))),
    ADD CONSTRAINT deposit_wallets_status_check CHECK (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('allocating'::character varying)::text, ('active'::character varying)::text, ('failed'::character varying)::text])));
CREATE INDEX idx_deposit_wallets_expired_lease ON public.deposit_wallets USING btree (lease_expires_at, id) WHERE ((status)::text = 'allocating'::text);
CREATE INDEX idx_deposit_wallets_ready ON public.deposit_wallets USING btree (next_attempt_at, created_at, id) WHERE ((status)::text = 'queued'::text);
CREATE INDEX idx_deposit_wallets_activated ON public.deposit_wallets USING btree (blockchain_id, completed_at) WHERE ((status)::text = 'active'::text);
CREATE OR REPLACE FUNCTION public.rebind_chain_signer_binding(target_network uuid, new_profile text, new_scheme text, new_coin_type bigint, new_address text, new_path text, rebound_by text, rebind_reason text, audit_id uuid)
 RETURNS integer
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    bound public.chain_signer_bindings%ROWTYPE;
    root uuid;
    next_revision integer;
    held jsonb;
BEGIN
    SELECT * INTO bound FROM public.chain_signer_bindings WHERE blockchain_id = target_network FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'network % has no treasury binding to replace', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_needs_a_binding';
    END IF;
    IF bound.signer_profile = new_profile AND bound.derivation_scheme = new_scheme AND bound.coin_type = new_coin_type
       AND bound.main_address = new_address AND bound.main_derivation_path = new_path THEN
        RAISE EXCEPTION 'the treasury is already bound to this identity'
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_changes_nothing';
    END IF;
    SELECT meta.id INTO root FROM public.wallet_meta AS meta WHERE meta.blockchain_id = target_network FOR UPDATE;
    -- The old seed's customer addresses would keep crediting money this seed can never sweep.
    IF EXISTS (SELECT 1 FROM public.deposit_wallets WHERE blockchain_id = target_network)
       OR EXISTS (SELECT 1 FROM public.wallets AS issued WHERE issued.meta_id = root AND issued."index" <> 0) THEN
        RAISE EXCEPTION 'network % issued customer addresses from the bound seed', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_customer_addresses';
    END IF;
    -- A ledger that counts anything here counts it at the old treasury.
    IF EXISTS (SELECT 1 FROM public.project_asset_postings WHERE blockchain_id = target_network) THEN
        RAISE EXCEPTION 'the ledger counts money on network %', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_ledger_counts_money';
    END IF;
    IF EXISTS (SELECT 1 FROM public.withdrawals
                WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed', 'cancelled')) THEN
        RAISE EXCEPTION 'a payout on network % is not finished', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_payout_in_flight';
    END IF;
    -- A walk of the old treasury would mark the new one's history complete.
    IF EXISTS (SELECT 1 FROM public.history_backfill_jobs AS job
                 JOIN public.wallets AS main ON main.id = job.wallet_id
                WHERE main.meta_id = root AND main."index" = 0
                  AND job.status NOT IN ('completed', 'failed', 'dead', 'cancelled')) THEN
        RAISE EXCEPTION 'the old treasury''s history walk on network % is still running', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_history_running';
    END IF;

    SELECT COALESCE(jsonb_agg(jsonb_build_object(
               'chain_asset_id', custody.chain_asset_id, 'amount', trim_scale(custody.treasury_balance)::text,
               'position', custody.position, 'read_at', custody.read_at) ORDER BY custody.chain_asset_id), '[]'::jsonb)
      INTO held
      FROM public.treasury_custody AS custody
     WHERE custody.blockchain_id = target_network AND custody.treasury_balance > 0;
    next_revision := COALESCE((SELECT max(revision) FROM public.chain_signer_binding_revisions
                                WHERE blockchain_id = target_network), 0) + 1;
    INSERT INTO public.chain_signer_binding_revisions (
        blockchain_id, revision,
        previous_signer_profile, previous_derivation_scheme, previous_coin_type, previous_main_address,
        previous_main_derivation_path,
        signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path,
        left_behind, audit_event_id, created_by, change_reason
    ) VALUES (
        target_network, next_revision,
        bound.signer_profile, bound.derivation_scheme, bound.coin_type, bound.main_address, bound.main_derivation_path,
        new_profile, new_scheme, new_coin_type, new_address, new_path,
        held, audit_id, rebound_by, rebind_reason
    );
    UPDATE public.chain_signer_bindings
       SET signer_profile = new_profile, derivation_scheme = new_scheme, coin_type = new_coin_type,
           main_address = new_address, main_derivation_path = new_path, activated_at = clock_timestamp(),
           created_by = rebound_by, change_reason = rebind_reason
     WHERE blockchain_id = target_network;
    IF root IS NOT NULL THEN
        UPDATE public.wallet_meta
           SET main_wallet = new_address, history_sync_status = 'pending', history_sync_failure_code = NULL,
               history_sync_failure_message = NULL, history_sync_failure_retryable = NULL,
               history_sync_completed_at = NULL, history_enrollment_attempts = 0, history_enrollment_error = NULL,
               history_enrollment_error_at = NULL
         WHERE id = root;
        UPDATE public.wallets AS main SET address = new_address, derivation_path = new_path
         WHERE main.meta_id = root AND main."index" = 0;
    END IF;
    DELETE FROM public.treasury_custody WHERE blockchain_id = target_network;
    RETURN next_revision;
END;
$function$;
CREATE OR REPLACE FUNCTION public.purge_network_data(target_network uuid, forget_custody boolean)
 RETURNS jsonb
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
 SET lock_timeout TO '10s'
AS $function$
DECLARE
    pending jsonb := '{}';
    removed jsonb := '{}';
    switched text[] := '{}';
    progressed boolean;
    gone bigint;
    entry record;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.blockchains WHERE id = target_network) THEN
        RAISE EXCEPTION 'no network %', target_network USING ERRCODE = '55000', CONSTRAINT = 'start_over_no_network';
    END IF;
    FOR entry IN SELECT * FROM public.network_data_relations() LOOP
        EXECUTE format('LOCK TABLE public.%I IN SHARE ROW EXCLUSIVE MODE', entry.relation);
        pending := pending || jsonb_build_object(entry.relation, entry.predicate);
    END LOOP;
    IF EXISTS (SELECT 1 FROM public.withdrawals
                WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed'))
       OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_runs
                   WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed')) THEN
        RAISE EXCEPTION 'a payout or sweep on network % is not finished', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'start_over_refused_payout_in_flight';
    END IF;
    INSERT INTO public.retired_payout_references (external_id, blockchain_id, withdrawal_id)
    SELECT payout.external_id, payout.blockchain_id, payout.id FROM public.withdrawals AS payout
     WHERE payout.blockchain_id = target_network AND payout.external_id IS NOT NULL;
    -- A replay must not hand out an address or a payout that is gone.
    DELETE FROM public.idempotency_keys AS key
     WHERE key.resource_id IN (SELECT id FROM public.deposit_wallets WHERE blockchain_id = target_network)
        OR key.resource_id IN (SELECT id FROM public.withdrawals WHERE blockchain_id = target_network);
    FOR entry IN
        SELECT c.relname, t.tgname
          FROM pg_trigger AS t
          JOIN pg_class AS c ON c.oid = t.tgrelid
          JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
         WHERE NOT t.tgisinternal AND t.tgenabled = 'O' AND pending ? c.relname
         ORDER BY c.relname, t.tgname
    LOOP
        EXECUTE format('ALTER TABLE public.%I DISABLE TRIGGER %I', entry.relname, entry.tgname);
        switched := switched || ARRAY[entry.relname, entry.tgname];
    END LOOP;
    -- Children before parents, found by the foreign keys themselves: a table still referenced waits for a later round.
    LOOP
        progressed := false;
        FOR entry IN SELECT * FROM jsonb_each_text(pending) ORDER BY key LOOP
            BEGIN
                EXECUTE format('DELETE FROM public.%I WHERE %s', entry.key, entry.value) USING target_network;
                GET DIAGNOSTICS gone = ROW_COUNT;
                pending := pending - entry.key;
                progressed := true;
                IF gone > 0 THEN
                    removed := removed || jsonb_build_object(entry.key, gone);
                END IF;
            EXCEPTION WHEN foreign_key_violation OR restrict_violation THEN
                NULL;
            END;
        END LOOP;
        EXIT WHEN pending = '{}';
        IF NOT progressed THEN
            RAISE EXCEPTION 'rows of network % are still referenced from %', target_network,
                (SELECT string_agg(key, ', ') FROM jsonb_object_keys(pending) AS key)
                USING ERRCODE = '55000', CONSTRAINT = 'start_over_rows_still_referenced';
        END IF;
    END LOOP;
    FOR i IN 1 .. coalesce(array_length(switched, 1), 0) / 2 LOOP
        EXECUTE format('ALTER TABLE public.%I ENABLE TRIGGER %I', switched[2 * i - 1], switched[2 * i]);
    END LOOP;
    UPDATE public.wallet_meta
       SET history_sync_status = 'pending', history_sync_failure_code = NULL, history_sync_failure_message = NULL,
           history_sync_failure_retryable = NULL, history_sync_completed_at = NULL, history_enrollment_attempts = 0,
           history_enrollment_error = NULL, history_enrollment_error_at = NULL
     WHERE blockchain_id = target_network;
    IF forget_custody THEN
        DELETE FROM public.treasury_custody WHERE blockchain_id = target_network;
        GET DIAGNOSTICS gone = ROW_COUNT;
        IF gone > 0 THEN
            removed := removed || jsonb_build_object('treasury_custody', gone);
        END IF;
    END IF;
    RETURN removed;
END;
$function$;
CREATE OR REPLACE FUNCTION public.protect_deposit_wallet_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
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
$function$;
DROP TRIGGER deposit_wallets_console_notify_update ON public.deposit_wallets;
CREATE TRIGGER deposit_wallets_console_notify_update
    AFTER UPDATE OF status, address, routing_tag, actual_address_type, attempt_count, last_error,
                    failure_code, failure_message, history_sync_status, history_sync_failure_code,
                    history_sync_failure_message, history_sync_completed_at
    ON public.deposit_wallets
    FOR EACH ROW
    WHEN ((OLD.status, OLD.address, OLD.routing_tag, OLD.actual_address_type, OLD.attempt_count,
           OLD.last_error, OLD.failure_code, OLD.failure_message, OLD.history_sync_status,
           OLD.history_sync_failure_code, OLD.history_sync_failure_message,
           OLD.history_sync_completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.address, NEW.routing_tag, NEW.actual_address_type, NEW.attempt_count,
           NEW.last_error, NEW.failure_code, NEW.failure_message, NEW.history_sync_status,
           NEW.history_sync_failure_code, NEW.history_sync_failure_message,
           NEW.history_sync_completed_at))
    EXECUTE FUNCTION public.notify_console_change();
CREATE OR REPLACE FUNCTION public.hold_new_work_during_recovery()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    claimed boolean;
    exhausted boolean := FALSE;
BEGIN
    IF TG_TABLE_NAME = 'withdrawals' THEN
        claimed := OLD.status = 'queued' AND NEW.status = 'signing';
        exhausted := NEW.status = 'failed' AND OLD.status <> 'failed' AND
                     COALESCE(NEW.failure_code, '') = 'attempts_exhausted';
    ELSIF TG_TABLE_NAME = 'deposit_wallets' THEN
        claimed := NEW.attempt_count > OLD.attempt_count;
    ELSE
        claimed := NEW.lease_fencing_token > OLD.lease_fencing_token;
    END IF;
    -- Nested, not ANDed: every other update of these rows reads nothing.
    IF NOT claimed AND NOT exhausted THEN
        RETURN NEW;
    END IF;
    IF NOT public.recovery_hold_open() THEN
        RETURN NEW;
    END IF;
    IF exhausted THEN
        RAISE EXCEPTION 'withdrawal % keeps its last attempt while a point-in-time recovery is open: recovery-match-payout settles it on a transfer that paid it, and its lane fails it once the recovery is accepted; run fiatless recovery-status',
            NEW.id
            USING ERRCODE = '55000';
    END IF;
    -- recovery-match-payout's own claim settles a payout the chain shows paid; it signs nothing.
    IF TG_TABLE_NAME = 'withdrawals' AND EXISTS (
        SELECT 1
          FROM public.recovery_outflow_decisions AS decision
          JOIN public.recovery_holds AS hold ON hold.id = decision.hold_id AND hold.accepted_at IS NULL
         WHERE decision.withdrawal_id = NEW.id) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% % waits while a point-in-time recovery is open: run fiatless recovery-status',
        TG_TABLE_NAME, NEW.id
        USING ERRCODE = '55000';
END;
$function$;
CREATE TRIGGER deposit_wallets_recovery_hold BEFORE UPDATE ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();

ALTER TABLE public.history_backfill_job_assets
    ADD COLUMN created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL;
DROP INDEX public.idx_history_backfill_jobs_ready;
ALTER TABLE public.history_backfill_jobs
    DROP CONSTRAINT history_backfill_jobs_status_check,
    DROP CONSTRAINT ck_history_backfill_jobs_retry,
    DROP CONSTRAINT ck_history_backfill_jobs_terminal,
    DROP CONSTRAINT ck_history_backfill_jobs_boundary,
    ADD COLUMN boundary_captured_at timestamp(6) with time zone,
    ADD COLUMN last_attempt_at timestamp(6) with time zone,
    ADD COLUMN updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL;
ALTER TABLE public.history_backfill_jobs DISABLE TRIGGER USER;
UPDATE public.history_backfill_jobs
   SET boundary_captured_at = created_at, updated_at = greatest(created_at, last_error_at, completed_at);
ALTER TABLE public.history_backfill_jobs ENABLE TRIGGER USER;
ALTER TABLE public.history_backfill_jobs
    ALTER COLUMN boundary_captured_at SET NOT NULL,
    ADD CONSTRAINT history_backfill_jobs_status_check CHECK (((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('running'::character varying)::text, ('retry'::character varying)::text, ('completed'::character varying)::text, ('failed'::character varying)::text, ('dead'::character varying)::text, ('cancelled'::character varying)::text]))),
    ADD CONSTRAINT ck_history_backfill_jobs_retry CHECK (((((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])) AND (next_attempt_at IS NOT NULL)) OR ((status)::text <> ALL (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])))),
    ADD CONSTRAINT ck_history_backfill_jobs_terminal CHECK (((((status)::text = ANY (ARRAY[('completed'::character varying)::text, ('failed'::character varying)::text, ('dead'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('completed'::character varying)::text, ('failed'::character varying)::text, ('dead'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NULL)))),
    ADD CONSTRAINT ck_history_backfill_jobs_boundary CHECK ((((frozen_upper_boundary IS NULL) AND (boundary_captured_at IS NULL)) OR ((frozen_upper_boundary IS NOT NULL) AND (jsonb_typeof(frozen_upper_boundary) = 'object'::text) AND (boundary_captured_at IS NOT NULL)))),
    ADD CONSTRAINT history_backfill_jobs_check CHECK (((boundary_captured_at IS NULL) OR (boundary_captured_at >= created_at))),
    ADD CONSTRAINT history_backfill_jobs_check1 CHECK (((last_attempt_at IS NULL) OR (last_attempt_at >= created_at))),
    ADD CONSTRAINT history_backfill_jobs_check4 CHECK ((updated_at >= created_at));
CREATE INDEX idx_history_backfill_jobs_ready ON public.history_backfill_jobs
    USING btree (blockchain_id, provider, stream, next_attempt_at, created_at, id) WHERE status IN ('pending', 'retry');
CREATE OR REPLACE FUNCTION public.protect_history_backfill_job_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF OLD.status IN ('completed', 'failed', 'dead', 'cancelled') THEN
        RAISE EXCEPTION 'terminal history backfill jobs are immutable; create a new generation'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.stream IS DISTINCT FROM OLD.stream OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'history backfill job identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.frozen_upper_boundary IS NOT NULL AND (
       NEW.frozen_upper_boundary IS DISTINCT FROM OLD.frozen_upper_boundary OR
       NEW.boundary_captured_at IS DISTINCT FROM OLD.boundary_captured_at) THEN
        RAISE EXCEPTION 'history backfill upper boundary is frozen once captured'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

GRANT UPDATE, DELETE ON TABLE public.chain_ingest_conflicts TO fiatless_runtime;
DROP INDEX public.uq_chain_ingest_conflicts_event;
ALTER TABLE public.chain_ingest_conflicts
    ADD COLUMN status character varying(16) DEFAULT 'open'::character varying NOT NULL,
    ADD COLUMN resolved_at timestamp(6) with time zone,
    ADD COLUMN resolved_by character varying(255),
    ADD COLUMN resolution text,
    ADD CONSTRAINT chain_ingest_conflicts_check CHECK (((resolved_at IS NULL) OR (resolved_at >= detected_at))),
    ADD CONSTRAINT chain_ingest_conflicts_status_check CHECK (((status)::text = ANY (ARRAY[('open'::character varying)::text, ('resolved'::character varying)::text, ('rejected'::character varying)::text]))),
    ADD CONSTRAINT ck_chain_ingest_conflicts_resolution CHECK (((((status)::text = 'open'::text) AND (resolved_at IS NULL) AND (resolved_by IS NULL) AND (resolution IS NULL)) OR (((status)::text = ANY (ARRAY[('resolved'::character varying)::text, ('rejected'::character varying)::text])) AND (resolved_at IS NOT NULL) AND (resolved_by IS NOT NULL) AND (btrim((resolved_by)::text) <> ''::text) AND (resolution IS NOT NULL) AND (btrim(resolution) <> ''::text))));
CREATE UNIQUE INDEX uq_chain_ingest_conflicts_open_event ON public.chain_ingest_conflicts USING btree (blockchain_id, event_key) WHERE ((status)::text = 'open'::text);
CREATE INDEX idx_chain_ingest_conflicts_status ON public.chain_ingest_conflicts USING btree (status, detected_at, id);
CREATE FUNCTION public.protect_chain_ingest_conflict_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF OLD.status <> 'open' THEN
        RAISE EXCEPTION 'resolved ingest conflicts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.event_key IS DISTINCT FROM OLD.event_key OR
       NEW.incumbent_source IS DISTINCT FROM OLD.incumbent_source OR
       NEW.observed_source IS DISTINCT FROM OLD.observed_source OR
       NEW.incumbent_content_hash IS DISTINCT FROM OLD.incumbent_content_hash OR
       NEW.observed_content_hash IS DISTINCT FROM OLD.observed_content_hash OR
       NEW.details IS DISTINCT FROM OLD.details OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at THEN
        RAISE EXCEPTION 'ingest conflict evidence is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;
CREATE TRIGGER chain_ingest_conflicts_identity_immutable BEFORE UPDATE ON public.chain_ingest_conflicts FOR EACH ROW EXECUTE FUNCTION public.protect_chain_ingest_conflict_identity();
GRANT EXECUTE ON FUNCTION public.protect_chain_ingest_conflict_identity() TO fiatless_runtime;

COMMIT;
