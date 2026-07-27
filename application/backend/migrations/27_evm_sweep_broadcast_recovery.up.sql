BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- Migration 27 completes only the durable exact-byte broadcast/recovery
-- contract. It does not compose a worker or enable EVM sweeping.
DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 27 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

LOCK TABLE public.evm_sweep_sessions, public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_broadcast_attempts,
           public.evm_sweep_reconciliation_cases
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.chain_asset_states, public.chain_runtime_identities
    IN SHARE ROW EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM public.chain_asset_states AS state
         WHERE state.sweep_enabled
           AND EXISTS (
               SELECT 1
                 FROM public.chain_runtime_identities AS runtime
                WHERE runtime.blockchain_id = state.blockchain_id
                  AND runtime.namespace = 'eip155'
           )
    ) THEN
        RAISE EXCEPTION 'cannot install migration 27 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_reconciliation_cases) OR
       EXISTS (
           SELECT 1
             FROM public.evm_sweep_leg_executions
            WHERE status IN ('broadcast','reconciliation_required')
       ) OR EXISTS (
           SELECT 1
             FROM public.evm_sweep_nonce_allocations
            WHERE status IN ('broadcast','reconciliation_required')
       ) OR EXISTS (
           SELECT 1
             FROM public.evm_sweep_broadcast_attempts
            WHERE status <> 'started'
               OR reconciliation_case_id IS NOT NULL
               OR safe_context IS DISTINCT FROM
                  '{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb
       ) THEN
        RAISE EXCEPTION 'cannot install migration 27 while inherited broadcast or reconciliation evidence exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP INDEX public.idx_evm_sweep_broadcast_attempts_started;
DROP INDEX public.idx_evm_sweep_reconciliation_claim;

ALTER TABLE public.evm_sweep_broadcast_attempts
    DROP CONSTRAINT evm_sweep_broadcast_attempts_status_check,
    ADD COLUMN provider_reference TEXT,
    ADD COLUMN safe_error_code VARCHAR(100),
    ADD COLUMN completed_at TIMESTAMPTZ(6),
    ADD COLUMN updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    ADD CONSTRAINT ck_evm_sweep_broadcast_attempts_status
        CHECK (status IN ('started','accepted','rejected','ambiguous')),
    ADD CONSTRAINT ck_evm_sweep_broadcast_attempts_result CHECK (
        (
            status = 'started' AND completed_at IS NULL AND
            provider_reference IS NULL AND safe_error_code IS NULL
        ) OR (
            status = 'accepted' AND completed_at IS NOT NULL AND
            provider_reference ~ '^0x[0-9a-f]{64}$' AND
            safe_error_code IS NULL
        ) OR (
            status IN ('rejected','ambiguous') AND
            completed_at IS NOT NULL AND provider_reference IS NULL AND
            safe_error_code ~ '^[a-z][a-z0-9_]{0,99}$'
        )
    ),
    ADD CONSTRAINT ck_evm_sweep_broadcast_attempts_completed_at
        CHECK (completed_at IS NULL OR completed_at >= started_at),
    ADD CONSTRAINT ck_evm_sweep_broadcast_attempts_updated_at
        CHECK (
            updated_at >= created_at AND
            updated_at >= started_at AND
            (completed_at IS NULL OR updated_at >= completed_at)
        );

ALTER TABLE public.evm_sweep_reconciliation_cases
    DROP CONSTRAINT evm_sweep_reconciliation_cases_status_check,
    ADD COLUMN resolution_code VARCHAR(100),
    ADD COLUMN resolution_actor_id VARCHAR(255),
    ADD COLUMN resolved_at TIMESTAMPTZ(6),
    ADD CONSTRAINT ck_evm_sweep_reconciliation_status CHECK (
        status IN (
            'pending','running','retry','operator_attention','resolved'
        )
    ),
    ADD CONSTRAINT ck_evm_sweep_reconciliation_queue CHECK (
        (
            status IN ('pending','retry') AND
            next_attempt_at IS NOT NULL
        ) OR (
            status NOT IN ('pending','retry') AND
            next_attempt_at IS NULL
        )
    ),
    ADD CONSTRAINT ck_evm_sweep_reconciliation_error CHECK (
        (
            last_safe_error_code IS NULL AND last_error_at IS NULL
        ) OR (
            last_safe_error_code ~ '^[a-z][a-z0-9_]{0,99}$' AND
            last_error_at IS NOT NULL
        )
    ),
    ADD CONSTRAINT ck_evm_sweep_reconciliation_resolution CHECK (
        (
            status = 'resolved' AND
            resolution_code IN (
                'observed_exact_transaction','rebroadcast_accepted'
            ) AND
            resolution_actor_id IS NOT NULL AND
            btrim(resolution_actor_id) <> '' AND
            resolved_at IS NOT NULL
        ) OR (
            status <> 'resolved' AND
            resolution_code IS NULL AND resolution_actor_id IS NULL AND
            resolved_at IS NULL
        )
    ),
    ADD CONSTRAINT ck_evm_sweep_reconciliation_resolved_at
        CHECK (resolved_at IS NULL OR resolved_at >= created_at);

CREATE INDEX idx_evm_sweep_broadcast_attempts_started
    ON public.evm_sweep_broadcast_attempts(started_at, id)
    WHERE status = 'started';

CREATE UNIQUE INDEX uq_evm_sweep_broadcast_attempts_reconciliation_fence
    ON public.evm_sweep_broadcast_attempts(
        reconciliation_case_id, reconciliation_fencing_token
    )
    WHERE reconciliation_case_id IS NOT NULL;

CREATE INDEX idx_evm_sweep_reconciliation_ready
    ON public.evm_sweep_reconciliation_cases(next_attempt_at, created_at, id)
    WHERE status IN ('pending','retry');

CREATE INDEX idx_evm_sweep_reconciliation_expired_lease
    ON public.evm_sweep_reconciliation_cases(lease_expires_at, id)
    WHERE status = 'running';

CREATE INDEX idx_evm_sweep_reconciliation_attention
    ON public.evm_sweep_reconciliation_cases(attention_requested_at, id)
    WHERE status = 'operator_attention';

-- New attempts are always durable "started" evidence. Initial and
-- reconciliation attempts are both admitted only by their current fenced
-- owner. Final send authorization remains an in-transaction Go decision while
-- the same evidence is locked; it is not a second durable state.
CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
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
        IF NEW.attempt_number <> current_attempt_count + 1 OR
           NEW.attempt_number <> current_fence + 1 THEN
            RAISE EXCEPTION 'reconciliation EVM sweep attempt number must match its exact claim fence'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- A started row may become exactly one terminal result. Accepted rows bind the
-- provider reference to the immutable transaction hash. Cleanup/recovery can
-- finish a started row after its lease expires, but cannot change its original
-- owner or fence.
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    governing_status TEXT;
    governing_fence BIGINT;
    governing_owner TEXT;
    governing_lease_expires_at TIMESTAMPTZ;
    expected_hash TEXT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.attempt_number IS DISTINCT FROM OLD.attempt_number OR
       NEW.attempt_token IS DISTINCT FROM OLD.attempt_token OR
       NEW.execution_fencing_token IS DISTINCT FROM OLD.execution_fencing_token OR
       NEW.reconciliation_case_id IS DISTINCT FROM OLD.reconciliation_case_id OR
       NEW.reconciliation_fencing_token IS DISTINCT FROM OLD.reconciliation_fencing_token OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.worker_id IS DISTINCT FROM OLD.worker_id OR
       NEW.started_at IS DISTINCT FROM OLD.started_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempt updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status <> 'started' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep broadcast attempts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND
        NEW.status IN ('accepted','rejected','ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep broadcast attempt status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF OLD.reconciliation_case_id IS NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO governing_status, governing_fence, governing_owner,
               governing_lease_expires_at
          FROM public.evm_sweep_leg_executions
         WHERE id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR governing_status <> 'signing' OR
           governing_fence IS DISTINCT FROM OLD.execution_fencing_token OR
           governing_owner IS DISTINCT FROM OLD.worker_id THEN
            RAISE EXCEPTION 'EVM sweep attempt no longer belongs to its fenced signing owner'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO governing_status, governing_fence, governing_owner,
               governing_lease_expires_at
          FROM public.evm_sweep_reconciliation_cases
         WHERE id = OLD.reconciliation_case_id
           AND signed_transaction_intent_id = OLD.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR governing_status <> 'running' OR
           governing_fence IS DISTINCT FROM OLD.reconciliation_fencing_token OR
           governing_owner IS DISTINCT FROM OLD.worker_id THEN
            RAISE EXCEPTION 'EVM sweep attempt no longer belongs to its fenced reconciliation owner'
                USING ERRCODE = '40001';
        END IF;
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF NEW IS DISTINCT FROM OLD THEN
            RAISE EXCEPTION 'started EVM sweep attempt changes require a terminal result'
                USING ERRCODE = '55000';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.status = 'accepted' THEN
        IF governing_lease_expires_at IS NULL OR
           governing_lease_expires_at <= clock_timestamp() OR
           OLD.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb OR
           NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"network_send_attempted":true,"phase":"accepted"}'::jsonb THEN
            RAISE EXCEPTION 'accepted EVM sweep attempt requires its live fenced exact-byte callback'
                USING ERRCODE = '40001';
        END IF;
        SELECT tx_hash
          INTO expected_hash
          FROM public.evm_sweep_signed_transaction_intents
         WHERE id = OLD.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id;
        IF NOT FOUND OR NEW.provider_reference IS DISTINCT FROM expected_hash THEN
            RAISE EXCEPTION 'accepted EVM sweep provider reference must equal the immutable transaction hash'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.status = 'rejected' THEN
        IF NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"rejected"}'::jsonb THEN
            RAISE EXCEPTION 'rejected EVM sweep attempt must prove no network send was attempted'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.status = 'ambiguous' THEN
        IF NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"phase":"ambiguous","send_outcome":"unknown"}'::jsonb THEN
            RAISE EXCEPTION 'ambiguous EVM sweep attempt must preserve an unknown exact-byte send outcome'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- Once exact signed evidence exists, lifecycle completion is proven by the
-- deferred five-table agreement below. This replacement intentionally permits
-- cleanup persistence after lease expiry and resolved reconciliation back to
-- broadcast; it still forbids reclaim/re-sign/fail/cancel of nonce evidence.
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    has_nonce_allocation BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep leg executions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.fee_reservation_id IS DISTINCT FROM OLD.fee_reservation_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.erc20_plan_leg_id IS DISTINCT FROM OLD.erc20_plan_leg_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.leg_ordinal IS DISTINCT FROM OLD.leg_ordinal OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('failed','operator_attention','cancelled') AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_nonce_allocations AS allocation
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
    ) INTO has_nonce_allocation;
    IF has_nonce_allocation AND OLD.status = 'signing' AND (
        NEW.status IN ('failed','cancelled') OR
        (
            NEW.status = 'signing' AND (
                NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
                NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
                NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
                NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
                NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at
            )
        )
    ) THEN
        RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN ('reconciliation_required','operator_attention')) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep leg execution status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'signing' THEN
            IF NEW.lease_owner IS NOT DISTINCT FROM OLD.lease_owner AND
               NEW.lease_acquired_at IS NOT DISTINCT FROM OLD.lease_acquired_at AND
               NEW.lease_fencing_token = OLD.lease_fencing_token AND
               NEW.attempt_count = OLD.attempt_count AND
               NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
               OLD.lease_expires_at > clock_timestamp() AND
               NEW.lease_expires_at >= OLD.lease_expires_at AND
               NEW.lease_expires_at > clock_timestamp() THEN
                NULL;
            ELSIF NOT has_nonce_allocation AND
                  OLD.lease_expires_at <= clock_timestamp() AND
                  NEW.lease_fencing_token = OLD.lease_fencing_token + 1 AND
                  NEW.attempt_count = OLD.attempt_count + 1 AND
                  NEW.lease_acquired_at >= OLD.lease_expires_at AND
                  NEW.lease_expires_at > NEW.lease_acquired_at AND
                  NEW.last_attempt_at IS NOT DISTINCT FROM NEW.lease_acquired_at AND
                  NEW.updated_at >= NEW.lease_acquired_at THEN
                NULL;
            ELSE
                RAISE EXCEPTION 'invalid EVM sweep signing lease renewal or reclaim'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep execution ownership can change only through a fenced claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep preparation claim requires exact next fence and attempt'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep signing completion cannot rewrite its claim fence'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status IN ('failed','cancelled') AND has_nonce_allocation THEN
            RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be failed or cancelled'
                USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
          NEW.attempt_count <> OLD.attempt_count OR
          NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
        RAISE EXCEPTION 'EVM sweep lifecycle transition cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_reconciliation_case()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_execution_status TEXT;
    current_allocation_status TEXT;
    current_attempt_status TEXT;
    current_attempt_case_id UUID;
    current_attempt_number INTEGER;
BEGIN
    IF NEW.generation <> 1 OR NEW.status <> 'pending' OR
       NEW.max_attempts <> 20 OR
       NEW.attempt_count <> 0 OR NEW.next_attempt_at IS NULL OR
       NEW.last_attempt_at IS NOT NULL OR NEW.lease_owner IS NOT NULL OR
       NEW.lease_acquired_at IS NOT NULL OR NEW.lease_expires_at IS NOT NULL OR
       NEW.lease_fencing_token <> 0 OR NEW.last_safe_error_code IS NOT NULL OR
       NEW.last_error_at IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL OR
       NEW.resolution_code IS NOT NULL OR NEW.resolution_actor_id IS NOT NULL OR
       NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep reconciliation case must start pending and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status, allocation.status, attempt.status,
           attempt.reconciliation_case_id, attempt.attempt_number
      INTO current_execution_status, current_allocation_status,
           current_attempt_status, current_attempt_case_id,
           current_attempt_number
      FROM public.evm_sweep_leg_executions AS execution
      JOIN public.evm_sweep_signed_transaction_intents AS intent
        ON intent.id = NEW.signed_transaction_intent_id
       AND intent.evm_sweep_leg_execution_id = execution.id
       AND intent.blockchain_id = execution.blockchain_id
      JOIN public.evm_sweep_nonce_allocations AS allocation
        ON allocation.id = intent.evm_sweep_nonce_allocation_id
       AND allocation.evm_sweep_leg_execution_id = execution.id
       AND allocation.blockchain_id = execution.blockchain_id
      JOIN public.evm_sweep_broadcast_attempts AS attempt
        ON attempt.id = NEW.broadcast_attempt_id
       AND attempt.signed_transaction_intent_id = intent.id
       AND attempt.evm_sweep_leg_execution_id = execution.id
       AND attempt.blockchain_id = execution.blockchain_id
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.project_id = NEW.project_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR SHARE OF execution, allocation;
    IF NOT FOUND OR current_execution_status <> 'reconciliation_required' OR
       current_allocation_status <> 'reconciliation_required' OR
       current_attempt_status NOT IN ('rejected','ambiguous') OR
       current_attempt_case_id IS NOT NULL OR current_attempt_number <> 1 THEN
        RAISE EXCEPTION 'new EVM sweep reconciliation case requires one terminal uncertain exact signed attempt'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_reconciliation_case()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    db_now TIMESTAMPTZ := clock_timestamp();
    has_started_fence_attempt BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep reconciliation cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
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
    IF OLD.status IN ('operator_attention','resolved') AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep reconciliation is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending','retry') AND NEW.status = 'running') OR
        (OLD.status IN ('pending','retry') AND
         NEW.status = 'operator_attention') OR
        (OLD.status = 'running' AND
         NEW.status IN ('retry','operator_attention','resolved'))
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
           OLD.attempt_count >= OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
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

-- This is the commit-time atomicity barrier for exact signed evidence. It
-- permits the prepared/no-send state, one accepted initial send, or one
-- reconciliation case; it rejects every split combination.
CREATE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(
    checked_execution_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    execution_status TEXT;
    intent_id UUID;
    allocation_status TEXT;
    initial_attempt_status TEXT;
    case_id UUID;
    case_status TEXT;
    case_fence BIGINT;
    -- Named distinctly from evm_sweep_reconciliation_cases.resolution_code so
    -- plpgsql cannot resolve the SELECT list ambiguously (SQLSTATE 42702).
    case_resolution_code TEXT;
BEGIN
    IF checked_execution_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep broadcast consistency requires an execution'
            USING ERRCODE = '23503';
    END IF;

    SELECT status
      INTO execution_status
      FROM public.evm_sweep_leg_executions
     WHERE id = checked_execution_id;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT intent.id, allocation.status
      INTO intent_id, allocation_status
      FROM public.evm_sweep_signed_transaction_intents AS intent
      JOIN public.evm_sweep_nonce_allocations AS allocation
        ON allocation.id = intent.evm_sweep_nonce_allocation_id
       AND allocation.evm_sweep_leg_execution_id =
           intent.evm_sweep_leg_execution_id
       AND allocation.blockchain_id = intent.blockchain_id
     WHERE intent.evm_sweep_leg_execution_id = checked_execution_id
     ORDER BY intent.signing_generation DESC
     LIMIT 1;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    IF (
        SELECT count(*)
          FROM public.evm_sweep_signed_transaction_intents
         WHERE evm_sweep_leg_execution_id = checked_execution_id
    ) <> 1 THEN
        RAISE EXCEPTION 'EVM sweep v1 execution requires exactly one immutable signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT status
      INTO initial_attempt_status
      FROM public.evm_sweep_broadcast_attempts
     WHERE signed_transaction_intent_id = intent_id
       AND reconciliation_case_id IS NULL;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'signed EVM sweep intent requires one initial durable broadcast attempt'
            USING ERRCODE = '23514';
    END IF;

    SELECT id, status, lease_fencing_token, resolution_code
      INTO case_id, case_status, case_fence, case_resolution_code
      FROM public.evm_sweep_reconciliation_cases
     WHERE signed_transaction_intent_id = intent_id;

    IF execution_status = 'signing' AND allocation_status = 'signed' THEN
        IF initial_attempt_status <> 'started' OR case_id IS NOT NULL THEN
            RAISE EXCEPTION 'prepared EVM sweep state requires one started initial attempt and no reconciliation'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'broadcast' AND
          allocation_status = 'broadcast' THEN
        IF case_id IS NULL THEN
            IF initial_attempt_status <> 'accepted' THEN
                RAISE EXCEPTION 'broadcast EVM sweep state requires its accepted initial attempt'
                    USING ERRCODE = '23514';
            END IF;
        ELSIF case_status <> 'resolved' OR
              initial_attempt_status NOT IN ('rejected','ambiguous') OR
              EXISTS (
                  SELECT 1
                    FROM public.evm_sweep_broadcast_attempts AS attempt
                   WHERE attempt.signed_transaction_intent_id = intent_id
                     AND attempt.status = 'started'
              ) OR (
                  case_resolution_code = 'rebroadcast_accepted' AND NOT EXISTS (
                      SELECT 1
                        FROM public.evm_sweep_broadcast_attempts AS attempt
                       WHERE attempt.reconciliation_case_id = case_id
                         AND attempt.status = 'accepted'
                  )
              ) OR (
                  case_resolution_code = 'observed_exact_transaction' AND EXISTS (
                      SELECT 1
                        FROM public.evm_sweep_broadcast_attempts AS attempt
                       WHERE attempt.reconciliation_case_id = case_id
                         AND attempt.status = 'accepted'
                  )
              ) THEN
            RAISE EXCEPTION 'resolved EVM sweep broadcast state does not match its exact attempt evidence'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'reconciliation_required' AND
          allocation_status = 'reconciliation_required' THEN
        IF initial_attempt_status NOT IN ('rejected','ambiguous') OR
           case_id IS NULL OR
           case_status NOT IN (
               'pending','running','retry','operator_attention'
           ) OR EXISTS (
               SELECT 1
                 FROM public.evm_sweep_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = intent_id
                  AND attempt.status = 'accepted'
           ) OR EXISTS (
               SELECT 1
                 FROM public.evm_sweep_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = intent_id
                  AND attempt.status = 'started'
                  AND NOT (
                      case_status = 'running' AND
                      attempt.reconciliation_case_id = case_id AND
                      attempt.reconciliation_fencing_token = case_fence
                  )
           ) THEN
            RAISE EXCEPTION 'EVM sweep reconciliation state does not match its terminal/root and current-fence evidence'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE FUNCTION public.check_evm_sweep_broadcast_state_consistency()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    checked_execution_id UUID;
BEGIN
    IF TG_TABLE_NAME = 'evm_sweep_leg_executions' THEN
        checked_execution_id := NEW.id;
    ELSIF TG_TABLE_NAME IN (
        'evm_sweep_nonce_allocations',
        'evm_sweep_signed_transaction_intents',
        'evm_sweep_broadcast_attempts',
        'evm_sweep_reconciliation_cases'
    ) THEN
        checked_execution_id := NEW.evm_sweep_leg_execution_id;
    ELSE
        RAISE EXCEPTION 'unsupported EVM sweep broadcast consistency relation'
            USING ERRCODE = '55000';
    END IF;
    PERFORM public.assert_evm_sweep_broadcast_state_consistency(
        checked_execution_id
    );
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER evm_sweep_executions_broadcast_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_leg_executions
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_allocations_broadcast_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_nonce_allocations
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_intents_broadcast_consistency
AFTER INSERT ON public.evm_sweep_signed_transaction_intents
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_attempts_broadcast_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_broadcast_attempts
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_reconciliation_broadcast_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_reconciliation_cases
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

-- Constraint triggers do not retroactively inspect migration-26 rows. Validate
-- every inherited signed execution explicitly before the migration can commit.
DO $$
DECLARE
    checked_execution_id UUID;
BEGIN
    FOR checked_execution_id IN
        SELECT DISTINCT intent.evm_sweep_leg_execution_id
          FROM public.evm_sweep_signed_transaction_intents AS intent
    LOOP
        PERFORM public.assert_evm_sweep_broadcast_state_consistency(
            checked_execution_id
        );
    END LOOP;
END;
$$;

REVOKE ALL PRIVILEGES ON FUNCTION
    public.assert_evm_sweep_broadcast_state_consistency(UUID),
    public.check_evm_sweep_broadcast_state_consistency()
FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;

-- updated_at is introduced by this migration, so the migration-26 insert grant
-- cannot mention it. The writer must set it explicitly: its NOT NULL default is
-- the transaction start time, which would violate updated_at >= started_at for
-- any attempt started later in the same transaction.
GRANT INSERT (updated_at)
    ON public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

GRANT UPDATE (
    status, provider_reference, safe_error_code, safe_context,
    completed_at, updated_at
) ON public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

GRANT UPDATE (
    resolution_code, resolution_actor_id, resolved_at
) ON public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

COMMIT;
