BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 53 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 53 -- signed EVM legs outlast a base-fee spike, and a nonce another transaction took releases.
--   * A reconciliation that finds the fee cap below the head's base fee refunds its claim, for payouts and
--     sweeps: the spike is back-pressure, not a delivery, so it never runs the budget out.
--   * A sweep reconciliation attempt is numbered by its claim fence alone: a refunded claim keeps its fence.
--   * evm_nonce_consumption_proofs records a node's account nonce at a canonical block the confirmation
--     policy calls confirmed. An allocation becomes 'replaced' only on such a proof above its nonce while
--     its own bytes are not on chain.
--   * A sweep leg on a replaced allocation parks as nonce_consumed_elsewhere: its item skips, its fee hold is
--     released and every open case beside it resolves, all under that code. A payout's holds are released
--     for it only once its allocation is replaced (the audited operator door does both).

-- The newest position the chain's confirmation policy calls confirmed, on a healthy checkpoint; NULL otherwise.
CREATE FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid) RETURNS bigint
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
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
       AND checkpoint.last_error IS NULL
       AND head.activated_at <= clock_timestamp()
       AND policy.activated_at <= clock_timestamp();
$$;

ALTER FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_confirmed_position(checked_blockchain_id uuid) TO fiatless_runtime;

-- What a node answered for an account's nonce at a canonical block the chain has confirmed: every nonce
-- below it is spent there. Insert-only evidence.
CREATE TABLE public.evm_nonce_consumption_proofs (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    address text NOT NULL,
    nonce numeric NOT NULL,
    block_id uuid NOT NULL,
    block_position bigint NOT NULL,
    block_hash text NOT NULL,
    account_nonce numeric NOT NULL,
    provider text NOT NULL,
    observed_by text NOT NULL,
    observed_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT evm_nonce_consumption_proofs_pkey PRIMARY KEY (id),
    CONSTRAINT fk_evm_nonce_consumption_proofs_block
        FOREIGN KEY (block_id, blockchain_id) REFERENCES public.chain_blocks (id, blockchain_id),
    CONSTRAINT uq_evm_nonce_consumption_proofs_block UNIQUE (blockchain_id, address, nonce, block_id),
    CONSTRAINT ck_evm_nonce_consumption_proofs_address CHECK (address ~ '^0x[0-9a-f]{40}$'),
    CONSTRAINT ck_evm_nonce_consumption_proofs_nonce CHECK (
        nonce >= 0 AND trunc(nonce) = nonce AND account_nonce > nonce AND
        trunc(account_nonce) = account_nonce AND account_nonce <= 18446744073709551615),
    CONSTRAINT ck_evm_nonce_consumption_proofs_block CHECK (block_position >= 0 AND btrim(block_hash) <> ''),
    CONSTRAINT ck_evm_nonce_consumption_proofs_observer CHECK (btrim(provider) <> '' AND btrim(observed_by) <> '')
);

ALTER TABLE public.evm_nonce_consumption_proofs OWNER TO fiatless_schema_owner;

-- Only at a canonical block the chain has confirmed, and never changed afterwards.
CREATE FUNCTION public.guard_evm_nonce_consumption_proof() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'a nonce consumption proof is evidence and never changes'
            USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.chain_blocks AS block
         WHERE block.id = NEW.block_id
           AND block.blockchain_id = NEW.blockchain_id
           AND block.position = NEW.block_position
           AND block.block_hash = NEW.block_hash
           AND block.status = 'canonical'
    ) OR (NEW.block_position <= public.evm_confirmed_position(NEW.blockchain_id)) IS NOT TRUE THEN
        RAISE EXCEPTION 'a nonce is proven consumed only at a canonical block the chain has confirmed'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.guard_evm_nonce_consumption_proof() OWNER TO fiatless_schema_owner;

CREATE TRIGGER evm_nonce_consumption_proofs_guard
    BEFORE INSERT OR UPDATE OR DELETE ON public.evm_nonce_consumption_proofs
    FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_consumption_proof();

GRANT SELECT, INSERT ON public.evm_nonce_consumption_proofs TO fiatless_runtime;

-- Another transaction took the nonce: a proof at a block still canonical and confirmed, and these bytes never landed.
CREATE FUNCTION public.evm_nonce_consumed_elsewhere(
    checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text
) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.evm_nonce_consumption_proofs AS proof
                 JOIN public.chain_blocks AS block
                   ON block.id = proof.block_id
                  AND block.blockchain_id = proof.blockchain_id
                  AND block.position = proof.block_position
                  AND block.block_hash = proof.block_hash
                  AND block.status = 'canonical'
                WHERE proof.blockchain_id = checked_blockchain_id
                  AND proof.address = lower(checked_address)
                  AND proof.nonce = checked_nonce
                  AND proof.block_position <= public.evm_confirmed_position(proof.blockchain_id)
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = checked_blockchain_id
                  AND landed.tx_hash = own_tx_hash
                  AND landed.state <> 'reverted'
           );
$$;

ALTER FUNCTION public.evm_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.evm_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text) TO fiatless_runtime;

CREATE OR REPLACE FUNCTION public.protect_outbound_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    exact_no_send_deferral BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound reconciliation cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.broadcast_attempt_id IS DISTINCT FROM OLD.broadcast_attempt_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound reconciliation case identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.attention_requested_at IS NOT NULL AND (
       NEW.attention_reason_code IS DISTINCT FROM OLD.attention_reason_code OR
       NEW.attention_requested_at IS DISTINCT FROM OLD.attention_requested_at) THEN
        RAISE EXCEPTION 'operator-attention evidence is immutable once requested'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('resolved', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal outbound reconciliation cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending', 'retry') AND NEW.status IN ('running', 'operator_attention', 'cancelled')) OR
        (OLD.status = 'running' AND NEW.status IN ('retry', 'resolved', 'operator_attention', 'cancelled')) OR
        (OLD.status = 'operator_attention' AND NEW.status IN ('resolved', 'cancelled'))
    ) THEN
        RAISE EXCEPTION 'invalid outbound reconciliation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('pending', 'retry') AND NEW.status = 'running' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.last_attempt_at IS NULL THEN
            RAISE EXCEPTION 'reconciliation claim must increment its fence/attempt and record attempt time exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'reconciliation lease fencing token may change only on claim'
            USING ERRCODE = '23514';
    END IF;

    exact_no_send_deferral := OLD.status = 'running' AND NEW.status = 'retry' AND
        OLD.attempt_count > 0 AND NEW.attempt_count = OLD.attempt_count - 1 AND
        NEW.last_safe_error_code = 'canonical_send_deferred' AND
        NEW.last_error_at IS NOT NULL AND EXISTS (
            SELECT 1
              FROM outbound_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
               AND attempt.signed_transaction_intent_id = OLD.signed_transaction_intent_id
               AND attempt.withdrawal_id = OLD.withdrawal_id
               AND attempt.blockchain_id = OLD.blockchain_id
               AND attempt.status = 'rejected'
               AND attempt.safe_error_code = 'canonical_send_deferred'
               AND attempt.safe_context =
                   '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"canonical_send_deferred"}'::jsonb
               AND attempt.completed_at IS NOT NULL
        );
    -- Version 53: a fee cap below the head's base fee sent nothing, so no attempt carries the claim's fence.
    exact_no_send_deferral := exact_no_send_deferral OR (
        OLD.status = 'running' AND NEW.status = 'retry' AND
        OLD.attempt_count > 0 AND NEW.attempt_count = OLD.attempt_count - 1 AND
        NEW.last_safe_error_code = 'reconciliation_max_fee_below_base_fee' AND
        NEW.last_error_at IS NOT NULL AND NOT EXISTS (
            SELECT 1
              FROM outbound_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
        ));
    IF NOT (OLD.status IN ('pending', 'retry') AND NEW.status = 'running') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count AND
       NOT exact_no_send_deferral THEN
        RAISE EXCEPTION 'reconciliation attempt count may change only on a fenced claim or exact no-send deferral'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'running' AND NEW.status = 'running' AND (
       NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
       NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
       NEW.lease_expires_at < OLD.lease_expires_at) THEN
        RAISE EXCEPTION 'running reconciliation lease ownership is fenced and expiry cannot decrease'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.resolution_audit_event_id IS NOT NULL THEN
        PERFORM 1
          FROM audit_events audit
         WHERE audit.id = NEW.resolution_audit_event_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'reconciliation resolution audit event does not exist'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF OLD.status = 'operator_attention' AND NEW.status IN ('resolved', 'cancelled') THEN
        IF NEW.resolution_audit_event_id IS NULL THEN
            RAISE EXCEPTION 'operator reconciliation resolution requires an audit event'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    db_now TIMESTAMPTZ := clock_timestamp();
    has_started_fence_attempt BOOLEAN;
    fee_refund BOOLEAN;
    consumed_exit BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep reconciliation cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.broadcast_attempt_id IS DISTINCT FROM OLD.broadcast_attempt_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep reconciliation identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep reconciliation updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'resolved' AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep reconciliation is immutable'
            USING ERRCODE = '55000';
    END IF;
    -- Version 53: a leg whose nonce another transaction took closes every open case beside it, evidence kept.
    consumed_exit := NEW.status = 'resolved' AND
        NEW.resolution_code IS NOT DISTINCT FROM 'nonce_consumed_elsewhere' AND
        OLD.status IN ('pending','retry','operator_attention') AND
        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND
        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND
        NEW.lease_fencing_token = OLD.lease_fencing_token AND
        NEW.attempt_count = OLD.attempt_count AND
        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND
        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND
        NEW.safe_context = OLD.safe_context AND
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
               AND allocation.blockchain_id = execution.blockchain_id
             WHERE execution.id = OLD.evm_sweep_leg_execution_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'nonce_consumed_elsewhere'
               AND allocation.status = 'replaced'
        );
    -- The one way out of operator_attention: the chain holds the exact signed hash, not reverted.
    IF OLD.status = 'operator_attention' AND NEW IS DISTINCT FROM OLD AND NOT consumed_exit AND (
        NEW.status = 'resolved' AND
        NEW.resolution_code = 'observed_exact_transaction' AND
        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND
        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND
        NEW.lease_fencing_token = OLD.lease_fencing_token AND
        NEW.attempt_count = OLD.attempt_count AND
        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND
        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND
        NEW.safe_context = OLD.safe_context AND
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_signed_transaction_intents AS intent
              JOIN public.chain_transactions AS landed
                ON landed.blockchain_id = intent.blockchain_id
               AND landed.tx_hash = intent.tx_hash
             WHERE intent.id = OLD.signed_transaction_intent_id
               AND intent.evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
               AND intent.blockchain_id = OLD.blockchain_id
               AND landed.state <> 'reverted'
        )
    ) IS NOT TRUE THEN
        RAISE EXCEPTION 'an escalated EVM sweep reconciliation may only adopt its exact landed transaction'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending','retry') AND NEW.status = 'running') OR
        (OLD.status IN ('pending','retry') AND
         NEW.status = 'operator_attention') OR
        (OLD.status = 'running' AND
         NEW.status IN ('retry','operator_attention','resolved')) OR
        (OLD.status = 'operator_attention' AND NEW.status = 'resolved') OR
        (OLD.status IN ('pending','retry') AND NEW.status = 'resolved' AND consumed_exit)
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep reconciliation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF OLD.status = 'running' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token =
                   OLD.lease_fencing_token
               AND attempt.status = 'started'
        ) INTO has_started_fence_attempt;
    END IF;

    -- Version 53: a fee cap below the head's base fee sent nothing, so its claim is refunded.
    fee_refund := OLD.status = 'running' AND NEW.status = 'retry' AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM 'reconciliation_max_fee_below_base_fee' AND
        NEW.attempt_count = OLD.attempt_count - 1 AND NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
        );

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'running' THEN
            IF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
               NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
               NEW.lease_fencing_token <> OLD.lease_fencing_token OR
               NEW.attempt_count <> OLD.attempt_count OR
               NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
               OLD.lease_expires_at <= db_now OR
               NEW.lease_expires_at < OLD.lease_expires_at OR
               NEW.lease_expires_at <= db_now THEN
                RAISE EXCEPTION 'invalid EVM sweep reconciliation heartbeat'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
              NEW.resolution_code IS DISTINCT FROM OLD.resolution_code OR
              NEW.resolution_actor_id IS DISTINCT FROM OLD.resolution_actor_id OR
              NEW.resolved_at IS DISTINCT FROM OLD.resolved_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation ownership and result can change only through a fenced transition'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND NEW.status = 'running' THEN
        IF OLD.next_attempt_at IS NULL OR OLD.next_attempt_at > db_now OR
           OLD.attempt_count >= OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.next_attempt_at IS NOT NULL OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation claim requires due work and exact next fence'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND NEW.status = 'retry' THEN
        IF has_started_fence_attempt OR
           (OLD.attempt_count >= OLD.max_attempts AND NOT fee_refund) OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           (NEW.attempt_count <> OLD.attempt_count AND NOT fee_refund) OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
           NEW.next_attempt_at IS NULL OR NEW.next_attempt_at < db_now OR
           NEW.last_safe_error_code IS NULL OR
           NEW.last_error_at IS NULL THEN
            RAISE EXCEPTION 'EVM sweep reconciliation retry requires terminalized send evidence and a classified schedule'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND
          NEW.status = 'operator_attention' THEN
        IF OLD.attempt_count < OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'only exhausted EVM sweep reconciliation may escalate without a new claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND
          NEW.status IN ('operator_attention','resolved') THEN
        IF has_started_fence_attempt OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation completion requires its exact fenced attempt to be terminal'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status = 'resolved' AND
           NEW.resolution_actor_id IS DISTINCT FROM OLD.lease_owner THEN
            RAISE EXCEPTION 'resolved EVM sweep reconciliation must record its fenced worker'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_fence BIGINT;
    current_status TEXT;
    current_fence BIGINT;
    current_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
    current_attempt_count INTEGER;
BEGIN
    IF NEW.status <> 'started' OR NEW.provider_reference IS NOT NULL OR
       NEW.safe_error_code IS NOT NULL OR NEW.completed_at IS NOT NULL OR
       NEW.safe_context IS DISTINCT FROM
           '{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb THEN
        RAISE EXCEPTION 'new EVM sweep attempt must start as exact persisted bytes with no send result'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution_fencing_token
      INTO intent_fence
      FROM public.evm_sweep_signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_fence IS DISTINCT FROM NEW.execution_fencing_token THEN
        RAISE EXCEPTION 'EVM sweep attempt fence must match its immutable signed intent'
            USING ERRCODE = '40001';
    END IF;

    IF NEW.reconciliation_case_id IS NULL AND
       NEW.reconciliation_fencing_token IS NULL THEN
        IF NEW.attempt_number <> 1 THEN
            RAISE EXCEPTION 'initial EVM sweep broadcast attempt number must be one'
                USING ERRCODE = '23514';
        END IF;
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner,
               current_lease_expires_at
          FROM public.evm_sweep_leg_executions
         WHERE id = NEW.evm_sweep_leg_execution_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'signing' OR
           current_fence IS DISTINCT FROM NEW.execution_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'EVM sweep attempt was created by a stale, expired, or non-signing worker'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        IF NEW.attempt_number <= 1 THEN
            RAISE EXCEPTION 'reconciliation EVM sweep attempt number must follow the initial attempt'
                USING ERRCODE = '23514';
        END IF;
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at,
               attempt_count
          INTO current_status, current_fence, current_owner,
               current_lease_expires_at, current_attempt_count
          FROM public.evm_sweep_reconciliation_cases
         WHERE id = NEW.reconciliation_case_id
           AND signed_transaction_intent_id = NEW.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'running' OR
           current_fence IS DISTINCT FROM NEW.reconciliation_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'EVM sweep attempt was created by a stale, expired, or non-running reconciliation worker'
                USING ERRCODE = '40001';
        END IF;
        -- Version 53: the fence alone numbers the attempt, since a refunded claim keeps its fence.
        IF NEW.attempt_number <> current_fence + 1 THEN
            RAISE EXCEPTION 'reconciliation EVM sweep attempt number must match its exact claim fence'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_nonce_allocation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM nonce allocations cannot be deleted or reused'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.nonce_state_id IS DISTINCT FROM OLD.nonce_state_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.nonce IS DISTINCT FROM OLD.nonce OR
       NEW.allocation_fencing_token IS DISTINCT FROM OLD.allocation_fencing_token OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.allocated_by IS DISTINCT FROM OLD.allocated_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM nonce allocation identity and fences are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('confirmed', 'replaced') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM nonce allocations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.signed_at IS NOT NULL AND NEW.signed_at IS DISTINCT FROM OLD.signed_at THEN
        RAISE EXCEPTION 'EVM nonce allocation signed timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.broadcast_at IS NOT NULL AND NEW.broadcast_at IS DISTINCT FROM OLD.broadcast_at THEN
        RAISE EXCEPTION 'EVM nonce allocation broadcast timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    -- Version 53: replaced only on proof that another transaction took the nonce and these bytes never landed.
    IF NEW.status = 'replaced' AND OLD.status IS DISTINCT FROM 'replaced' AND NOT EXISTS (
        SELECT 1
          FROM public.signed_transaction_intents AS intent
         WHERE intent.evm_nonce_allocation_id = OLD.id
           AND intent.withdrawal_id = OLD.withdrawal_id
           AND public.evm_nonce_consumed_elsewhere(OLD.blockchain_id, OLD.address, OLD.nonce, intent.tx_hash)
    ) THEN
        RAISE EXCEPTION 'an EVM nonce allocation is replaced only on proof that another transaction took its nonce'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND NEW.status IN ('signed', 'reconciliation_required')) OR
        (OLD.status = 'signed' AND NEW.status IN ('broadcast', 'reconciliation_required')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirmed', 'replaced', 'reconciliation_required')) OR
        (OLD.status = 'reconciliation_required' AND NEW.status IN ('signed', 'broadcast', 'confirmed', 'replaced'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM nonce allocation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_withdrawal_reservation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    posting_account UUID;
    posting_withdrawal UUID;
    posting_blockchain UUID;
    posting_asset UUID;
    posting_amount NUMERIC;
    posting_direction VARCHAR(8);
    posting_role VARCHAR(32);
    posting_source VARCHAR(32);
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'withdrawal reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.purpose IS DISTINCT FROM OLD.purpose OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('consumed', 'released') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status IN ('consumed', 'released')
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal reservation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'consumed' THEN
        SELECT project_asset_account_id, withdrawal_id, blockchain_id, chain_asset_id, amount, direction, role, source_type
          INTO posting_account, posting_withdrawal, posting_blockchain, posting_asset, posting_amount, posting_direction, posting_role, posting_source
          FROM project_asset_postings
         WHERE id = NEW.settlement_posting_id;
        IF NOT FOUND OR
           posting_account IS DISTINCT FROM NEW.project_asset_account_id OR
           posting_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
           posting_blockchain IS DISTINCT FROM NEW.blockchain_id OR
           posting_asset IS DISTINCT FROM NEW.chain_asset_id OR
           posting_direction <> 'debit' OR
           posting_amount > NEW.amount OR
           posting_source <> 'withdrawal_settlement' OR
           (NEW.purpose = 'principal' AND (
               posting_role <> 'principal' OR
               posting_amount IS DISTINCT FROM NEW.amount
           )) OR
           (NEW.purpose = 'network_fee' AND posting_role <> 'network_fee') THEN
            RAISE EXCEPTION 'reservation consumption must reference its matching settlement debit within the held amount'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    -- Version 53: released for a consumed nonce only once its payout's allocation is proven replaced.
    IF NEW.status = 'released' AND OLD.status = 'active' AND
       NEW.release_reason_code = 'nonce_consumed_elsewhere' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_nonce_allocations AS allocation
         WHERE allocation.withdrawal_id = NEW.withdrawal_id
           AND allocation.blockchain_id = NEW.blockchain_id
           AND allocation.status = 'replaced'
    ) THEN
        RAISE EXCEPTION 'a payout hold is released for a consumed nonce only once its nonce is proven taken'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_nonce_allocation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep nonce allocations cannot be deleted or reused'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.nonce_state_id IS DISTINCT FROM OLD.nonce_state_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.execution_fencing_token IS DISTINCT FROM OLD.execution_fencing_token OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.nonce IS DISTINCT FROM OLD.nonce OR
       NEW.allocation_fencing_token IS DISTINCT FROM OLD.allocation_fencing_token OR
       NEW.allocated_by IS DISTINCT FROM OLD.allocated_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation identity and fences are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN (
           'confirmed','replaced','operator_attention','expired_unsent'
       ) AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep nonce allocations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.signed_at IS NOT NULL AND NEW.signed_at IS DISTINCT FROM OLD.signed_at THEN
        RAISE EXCEPTION 'EVM sweep allocation signed timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.broadcast_at IS NOT NULL AND
       NEW.broadcast_at IS DISTINCT FROM OLD.broadcast_at THEN
        RAISE EXCEPTION 'EVM sweep allocation broadcast timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.terminal_at IS NOT NULL AND
       NEW.terminal_at IS DISTINCT FROM OLD.terminal_at THEN
        RAISE EXCEPTION 'EVM sweep allocation terminal timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    -- Version 53: replaced only on proof that another transaction took the nonce and these bytes never landed.
    IF NEW.status = 'replaced' AND OLD.status IS DISTINCT FROM 'replaced' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents AS intent
         WHERE intent.evm_sweep_nonce_allocation_id = OLD.id
           AND intent.evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
           AND public.evm_nonce_consumed_elsewhere(OLD.blockchain_id, OLD.address, OLD.nonce, intent.tx_hash)
    ) THEN
        RAISE EXCEPTION 'an EVM sweep nonce allocation is replaced only on proof that another transaction took its nonce'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND
         NEW.status IN ('signed','reconciliation_required','operator_attention')) OR
        (OLD.status = 'signed' AND
         NEW.status IN (
             'broadcast','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'confirmed','replaced','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN (
             'signed','broadcast','confirmed','replaced','operator_attention',
             'expired_unsent'
         ))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep nonce allocation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    locked_account UUID;
    settled_total NUMERIC;
    settled_count INTEGER;
    completing_count INTEGER;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep fee reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.native_chain_asset_id IS DISTINCT FROM OLD.native_chain_asset_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep fee reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('released','consumed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep fee reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'active EVM sweep fee reservations change only by release or settlement'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (
            OLD.status = 'active' AND NEW.status = 'released' AND
            NEW.release_reason_code IN (
                'session_cancelled','expired_without_inclusion',
                'preparation_attempts_exhausted','rejected_before_send',
                'gas_top_up_failed','nonce_consumed_elsewhere'
            ) AND
            NEW.released_by IS NOT NULL AND btrim(NEW.released_by) <> '' AND
            NEW.terminal_at IS NOT NULL
        ) OR (
            OLD.status = 'active' AND NEW.status = 'consumed' AND
            NEW.terminal_at IS NOT NULL
        )
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep fee reservation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'consumed' THEN
        SELECT COALESCE(sum(settlement.amount), 0), count(*)
          INTO settled_total, settled_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id;
        -- The completing posting must be one of this hold's own fee
        -- settlements, so a hold can never be closed against a stranger.
        SELECT count(*) INTO completing_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id
           AND settlement.project_asset_posting_id = NEW.settlement_posting_id;
        -- A hold closed without a posting was charged nothing: every leg on
        -- it settled at zero (migration 27). Otherwise the completing posting
        -- must be one of its own settlements, as before.
        IF settled_count = 0 OR settled_total > NEW.amount OR (
               CASE WHEN NEW.settlement_posting_id IS NULL
                    THEN settled_total <> 0
                    ELSE completing_count <> 1
               END
           ) THEN
            RAISE EXCEPTION 'consumed EVM sweep fee reservation requires its own fee settlements within the reserved maximum'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT account.id
      INTO locked_account
      FROM public.project_asset_accounts AS account
     WHERE account.id = OLD.project_asset_account_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee reservation account disappeared'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
DECLARE
    has_expired_unsent_execution BOOLEAN;
    has_exhausted_preparation BOOLEAN;
    has_failed_top_up BOOLEAN;
    has_consumed_nonce BOOLEAN;
    has_consumed_fee_hold BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep items cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.derivation_path IS DISTINCT FROM OLD.derivation_path OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep item identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    -- 'settled' joins the terminal set. A finished sweep is spent evidence: a
    -- later session may already have enrolled this address for this asset, so
    -- reopening the row would put two live items on one lane behind the back of
    -- uq_evm_sweep_items_active_lane.
    IF OLD.status IN ('settled','skipped','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep items are immutable'
            USING ERRCODE = '55000';
    END IF;

    -- The proofs for the skip arms, read once and only when needed.
    has_expired_unsent_execution := FALSE;
    has_exhausted_preparation := FALSE;
    has_failed_top_up := FALSE;
    has_consumed_nonce := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'skipped' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'expired_unsent'
        ) INTO has_expired_unsent_execution;
        -- The second admitted proof, added by migration 112. An EVM execution can
        -- never expire unsent, because an EVM transaction carries no expiration to
        -- prove non-inclusion from, so before this arm existed a two-leg sweep
        -- whose token leg could never be prepared had NO exit at all: its hold
        -- stayed 'active' forever, and an active hold also keeps the address in
        -- active_evm_address_lanes, so the address became unsweepable for every
        -- asset.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'preparation_attempts_exhausted'
        ) INTO has_exhausted_preparation;
        -- Version 43: its gas top-up executed and failed on chain, so the token leg can never run.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.kind = 'gas_top_up'
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'protocol_execution_failed'
        ) INTO has_failed_top_up;
        -- Version 53: another transaction took its leg's nonce at a confirmed block, proven on the allocation.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
               AND allocation.blockchain_id = execution.blockchain_id
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'nonce_consumed_elsewhere'
               AND allocation.status = 'replaced'
        ) INTO has_consumed_nonce;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up AND NOT has_consumed_nonce THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only be skipped once its execution expired unsent, exhausted its preparation attempts, or its gas top-up failed, or another transaction took its nonce'
                USING ERRCODE = '55000';
        END IF;
        -- ck_evm_sweep_items_skip already demands a non-blank reason. Pinning the
        -- exact value is what stops this arm being reused for an unrelated skip:
        -- a released hold must always be traceable to the proof that justified it.
        IF has_expired_unsent_execution AND
           NEW.skip_reason_code IS DISTINCT FROM 'expired_unsent' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item requires the expired_unsent reason code'
                USING ERRCODE = '23514';
        END IF;
        -- The second arm pins its own code for the same reason. Accepting either
        -- code against either proof would let one arm launder the other's
        -- evidence, and the release_reason_code on the hold is chosen to match.
        IF NOT has_expired_unsent_execution AND has_exhausted_preparation AND
           NEW.skip_reason_code IS DISTINCT FROM 'preparation_attempts_exhausted' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on an exhausted preparation requires the preparation_attempts_exhausted reason code'
                USING ERRCODE = '23514';
        END IF;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           has_failed_top_up AND
           NEW.skip_reason_code IS DISTINCT FROM 'gas_top_up_failed' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on a failed gas top-up requires the gas_top_up_failed reason code'
                USING ERRCODE = '23514';
        END IF;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up AND
           NEW.skip_reason_code IS DISTINCT FROM 'nonce_consumed_elsewhere' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on a consumed nonce requires the nonce_consumed_elsewhere reason code'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    -- The proof for the settled arm. A consumed hold is the database's own
    -- statement that every leg this item's plan called for has charged its fee,
    -- so it is exactly the evidence "the sweep finished" needs. Anything weaker
    -- would let a writer free the address lane while a second leg is still in
    -- flight, and the next session would plan the same address twice.
    has_consumed_fee_hold := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'settled' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
             WHERE reservation.evm_sweep_item_id = NEW.id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.status = 'consumed'
        ) INTO has_consumed_fee_hold;
        IF NOT has_consumed_fee_hold THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only settle once its fee hold is consumed'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.skip_reason_code IS NOT NULL THEN
            RAISE EXCEPTION 'a settled EVM sweep item carries no skip reason'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('reserved','skipped','cancelled')) OR
        (OLD.status = 'reserved' AND NEW.status = 'cancelled') OR
        (OLD.status = 'reserved' AND NEW.status = 'skipped' AND
         (has_expired_unsent_execution OR has_exhausted_preparation OR
          has_failed_top_up OR has_consumed_nonce)) OR
        (OLD.status = 'reserved' AND NEW.status = 'settled' AND
         has_consumed_fee_hold)
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep item status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid)
 RETURNS void
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    IF checked_session_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep execution consistency requires a session'
            USING ERRCODE = '23503';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_leg_executions AS execution
          JOIN public.evm_sweep_items AS item
            ON item.id = execution.evm_sweep_item_id
           AND item.session_id = execution.session_id
          JOIN public.evm_sweep_sessions AS session
            ON session.id = execution.session_id
          JOIN public.evm_sweep_fee_reservations AS reservation
            ON reservation.id = execution.fee_reservation_id
           AND reservation.evm_sweep_item_id = execution.evm_sweep_item_id
         WHERE execution.session_id = checked_session_id
           AND (
               (
                   execution.status = 'cancelled' AND NOT (
                       session.status = 'cancelled' AND
                       item.status = 'cancelled' AND
                       reservation.status = 'released'
                   )
               ) OR (
                   -- Two legs share one hold, so the first to settle leaves it
                   -- active: it is still paying for the second. Which of the
                   -- two states is correct is decided below, by counting the
                   -- fees actually charged against it — and the item follows
                   -- the hold, reserved while it is active and settled once it
                   -- is consumed.
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 81. A SIBLING leg on this hold
                               -- expired unsent, which ends the plan: the item
                               -- leaves the lane skipped and the hold goes back
                               -- to the project. This leg is not being rewritten
                               -- and its spend is not being forgotten -- the fee
                               -- it charged is an immutable
                               -- evm_sweep_fee_settlements row, and the money
                               -- itself is a network_fee posting canonical
                               -- ingestion wrote against the same transaction.
                               -- The reservation released around them is a
                               -- MAXIMUM that was never reached, not the fee.
                               --
                               -- Without this arm the two-leg TRC-20 flow had no
                               -- ending at all: a settled gas top-up whose token
                               -- leg expired unsent could not have its hold
                               -- released, so migration 61 refused to complete
                               -- the session, so no second session could open
                               -- for that asset, so the asset stopped being
                               -- swept -- for every other wallet too, on one
                               -- wedged item.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code IN
                                   ('expired_without_inclusion','rejected_before_send') AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'expired_unsent'
                               )
                           ) OR (
                               -- MIGRATION 112. The same ending as migration 81's
                               -- arm above, reached the only way EVM can reach it:
                               -- a SIBLING leg on this hold exhausted its
                               -- preparation attempts and was escalated. EVM
                               -- cannot use the expired_unsent arm at all, because
                               -- an EVM transaction has no expiration to prove
                               -- non-inclusion from.
                               --
                               -- This settled leg is not rewritten and its spend is
                               -- not forgotten: its fee is an immutable
                               -- evm_sweep_fee_settlements row and the money is a
                               -- network_fee posting. The reservation released
                               -- around them is a MAXIMUM never reached.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'preparation_attempts_exhausted'
                               )
                           ) OR (
                               -- Version 53: a SIBLING leg's nonce was taken by another transaction.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'nonce_consumed_elsewhere'
                               )
                           )
                       )
                   )
               ) OR (
                   -- A parked execution keeps whichever hold state it held when
                   -- it parked: consumed if it had already settled, active if it
                   -- never got that far. Which one is not the schema's business
                   -- once a human owns the row, but it must still be one of them.
                   execution.status = 'operator_attention' AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 112's exit. An execution escalated
                               -- because its preparation attempts ran out has given
                               -- its hold back and skipped its item, the same shape
                               -- the expired_unsent arm takes. Narrowed to that
                               -- exact attention code, and all three codes must
                               -- agree, so no other operator_attention case is
                               -- relaxed by this.
                               execution.attention_reason_code = 'preparation_attempts_exhausted' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'preparation_attempts_exhausted' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted'
                           ) OR (
                               -- Version 43: a gas top-up that executed and failed on chain ends its
                               -- plan the same way; the fee it paid is its own settlement row.
                               execution.kind = 'gas_top_up' AND
                               execution.attention_reason_code = 'protocol_execution_failed' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'gas_top_up_failed' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'gas_top_up_failed'
                           ) OR (
                               -- Version 53: its own nonce was taken by another transaction at a confirmed block.
                               execution.attention_reason_code = 'nonce_consumed_elsewhere' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'nonce_consumed_elsewhere' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere'
                           )
                       )
                   )
               ) OR (
                   -- An expiration that passed with the bytes off-chain
                   -- means the fee was never spent, so the hold must go
                   -- back to the project. The item leaves the active lane
                   -- as skipped: a later session re-observes the balance
                   -- and plans afresh, which is why this is not a retry of
                   -- the same plan at a second signing generation.
                   execution.status = 'expired_unsent' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'skipped' AND
                       reservation.status = 'released' AND
                       reservation.release_reason_code IN ('expired_without_inclusion','rejected_before_send')
                   )
               ) OR (
                   execution.status NOT IN (
                       'cancelled','settled','reorg_pending','operator_attention',
                       'expired_unsent'
                   ) AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   -- `nonce IS NOT NULL` rather than mere existence: a
                   -- Tron allocation exists to hold the address lane and
                   -- burns no replay slot, so a leg that failed before it
                   -- ever signed is not evidence of a spendable nonce.
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                   )
               ) OR (
                   -- A nonce-bearing execution must never lose its hold. The
                   -- accepted set is active-or-consumed rather than active alone
                   -- so a settled leg that later parked still satisfies it; the
                   -- arms above already pin the exact hold for every status that
                   -- is not parked.
                   execution.status NOT IN (
                       'settled','reorg_pending','expired_unsent'
                   ) AND
                   (session.status <> 'planned' OR
                    item.status NOT IN ('reserved','settled') OR
                    reservation.status NOT IN ('active','consumed')) AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                          -- Version 43: except the nonce a failed top-up's own transaction spent.
                          AND NOT (
                              allocation.status = 'confirmed' AND
                              execution.status = 'operator_attention' AND
                              execution.kind = 'gas_top_up' AND
                              execution.attention_reason_code = 'protocol_execution_failed'
                          )
                          -- Version 53: nor one another transaction took, proven on the allocation.
                          AND NOT (
                              allocation.status = 'replaced' AND
                              execution.status = 'operator_attention' AND
                              execution.attention_reason_code = 'nonce_consumed_elsewhere'
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;

    -- A hold is consumed exactly when every leg its plan called for has charged
    -- its fee. Both directions matter: consuming early would release money the
    -- remaining leg still has to spend, and leaving it active once every leg
    -- has paid would hold the project's balance down forever.
    --
    -- The count is over fee settlements, not over legs currently in 'settled'.
    -- A settlement record is immutable evidence that money actually left; a
    -- leg's status is not, because a reorg moves a settled leg back out. Keying
    -- on the mutable one would demand that a consumed hold un-consume itself,
    -- which terminal-immutability forbids and which would be wrong anyway —
    -- the fee was really paid.
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND reservation.status IN ('active','consumed')
           AND (
               reservation.status = 'consumed'
           ) IS DISTINCT FROM (
               (
                   SELECT count(*)
                     FROM public.evm_sweep_fee_settlements AS settlement
                    WHERE settlement.fee_reservation_id = reservation.id
               ) = (
                   CASE
                       WHEN reservation.native_plan_id IS NOT NULL THEN 1
                       ELSE (
                           SELECT count(*)
                             FROM public.evm_sweep_erc20_plan_legs AS leg
                            WHERE leg.erc20_plan_id = reservation.erc20_plan_id
                              AND leg.blockchain_id = reservation.blockchain_id
                       )
                   END
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold is consumed exactly when every planned leg has charged its fee'
            USING ERRCODE = '23514';
    END IF;
END;
$function$;

-- Version 53: replaced is another transaction's nonce, whether or not these bytes ever reached a node.
ALTER TABLE public.evm_nonce_allocations
    DROP CONSTRAINT ck_evm_nonce_allocations_lifecycle;
ALTER TABLE public.evm_nonce_allocations
    ADD CONSTRAINT ck_evm_nonce_allocations_lifecycle CHECK (
        (status = 'allocated' AND signed_at IS NULL AND broadcast_at IS NULL AND terminal_at IS NULL) OR
        (status = 'signed' AND signed_at IS NOT NULL AND broadcast_at IS NULL AND terminal_at IS NULL) OR
        (status IN ('broadcast','reconciliation_required') AND signed_at IS NOT NULL AND terminal_at IS NULL) OR
        (status = 'confirmed' AND signed_at IS NOT NULL AND broadcast_at IS NOT NULL AND terminal_at IS NOT NULL) OR
        (status = 'replaced' AND signed_at IS NOT NULL AND terminal_at IS NOT NULL));

ALTER TABLE public.evm_sweep_nonce_allocations
    DROP CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle;
ALTER TABLE public.evm_sweep_nonce_allocations
    ADD CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle CHECK (
        (status = 'allocated' AND signed_at IS NULL AND broadcast_at IS NULL AND terminal_at IS NULL) OR
        (status = 'signed' AND signed_at IS NOT NULL AND broadcast_at IS NULL AND terminal_at IS NULL) OR
        (status = 'broadcast' AND signed_at IS NOT NULL AND broadcast_at IS NOT NULL AND terminal_at IS NULL) OR
        (status = 'reconciliation_required' AND signed_at IS NOT NULL AND terminal_at IS NULL) OR
        (status = 'confirmed' AND signed_at IS NOT NULL AND broadcast_at IS NOT NULL AND terminal_at IS NOT NULL) OR
        (status IN ('replaced','operator_attention','expired_unsent') AND signed_at IS NOT NULL AND
         terminal_at IS NOT NULL));

ALTER TABLE public.evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle;
ALTER TABLE public.evm_sweep_fee_reservations
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle
    CHECK (((((status)::text = 'active'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'released'::text) AND (release_reason_code IS NOT NULL) AND ((release_reason_code)::text = ANY (ARRAY[('session_cancelled'::character varying)::text, ('expired_without_inclusion'::character varying)::text, ('preparation_attempts_exhausted'::character varying)::text, ('rejected_before_send'::character varying)::text, ('gas_top_up_failed'::character varying)::text, ('nonce_consumed_elsewhere'::character varying)::text])) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'consumed'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at))));

ALTER TABLE public.evm_sweep_reconciliation_cases
    DROP CONSTRAINT ck_evm_sweep_reconciliation_resolution;
ALTER TABLE public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT ck_evm_sweep_reconciliation_resolution CHECK (
        (status = 'resolved'
            AND resolution_code IS NOT NULL
            AND resolution_code IN ('observed_exact_transaction', 'rebroadcast_accepted', 'nonce_consumed_elsewhere')
            AND resolution_actor_id IS NOT NULL AND btrim(resolution_actor_id) <> ''
            AND resolved_at IS NOT NULL)
        OR (status <> 'resolved'
            AND resolution_code IS NULL AND resolution_actor_id IS NULL
            AND resolved_at IS NULL)
    );

COMMIT;
