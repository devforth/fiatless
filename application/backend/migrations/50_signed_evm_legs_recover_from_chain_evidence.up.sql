BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 50 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 50 -- a signed EVM sweep leg recovers from chain evidence.
--   * An escalated reconciliation case adopts its exact landed transaction: operator_attention ->
--     resolved as observed_exact_transaction, only while chain_transactions holds the intent's hash
--     and the row is not reverted. The attention evidence stays on the resolved row.
--   * A broadcast leg no block takes at its signed fee, or whose nonce another transaction took, gets
--     an attention case beside it: generation 2 or 3, no attempt, opened in attention, closed by the
--     same exact-landing exit. Nothing is released.

ALTER TABLE public.evm_sweep_reconciliation_cases
    DROP CONSTRAINT ck_evm_sweep_reconciliation_attention;
ALTER TABLE public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT ck_evm_sweep_reconciliation_attention CHECK (
        (status = 'operator_attention' AND attention_reason_code IS NOT NULL AND
         btrim(attention_reason_code) <> '' AND attention_requested_at IS NOT NULL AND
         next_attempt_at IS NULL) OR
        (status = 'resolved' AND (
            (attention_reason_code IS NULL AND attention_requested_at IS NULL) OR
            (attention_reason_code IS NOT NULL AND btrim(attention_reason_code) <> '' AND
             attention_requested_at IS NOT NULL))) OR
        (status NOT IN ('operator_attention','resolved') AND
         attention_reason_code IS NULL AND attention_requested_at IS NULL));

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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
    -- The one way out of operator_attention: the chain holds the exact signed hash, not reverted.
    IF OLD.status = 'operator_attention' AND NEW IS DISTINCT FROM OLD AND (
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
        (OLD.status = 'operator_attention' AND NEW.status = 'resolved')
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

ALTER TABLE public.evm_sweep_reconciliation_cases
    ALTER COLUMN broadcast_attempt_id DROP NOT NULL;
ALTER TABLE public.evm_sweep_reconciliation_cases
    DROP CONSTRAINT uq_evm_sweep_reconciliation_intent;
ALTER TABLE public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT uq_evm_sweep_reconciliation_generation
    UNIQUE (signed_transaction_intent_id, generation);

CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_execution_status TEXT;
    current_allocation_status TEXT;
    current_attempt_status TEXT;
    current_attempt_case_id UUID;
    current_attempt_number INTEGER;
BEGIN
    -- An attention case beside a broadcast leg: no block takes it at its fee, or another transaction
    -- took its nonce. It has no attempt, so no claim, locator or broadcast assertion reads it.
    IF NEW.reason_code IN ('max_fee_below_base_fee','nonce_consumed_elsewhere') THEN
        IF NEW.generation <> (CASE NEW.reason_code WHEN 'max_fee_below_base_fee' THEN 2 ELSE 3 END) OR
           NEW.broadcast_attempt_id IS NOT NULL OR NEW.status <> 'operator_attention' THEN
            RAISE EXCEPTION 'an attention case opens in attention at its reason''s generation, with no attempt'
                USING ERRCODE = '23514';
        END IF;
        -- The foreign keys already tie the intent, the leg and the chain together.
        PERFORM 1
          FROM public.evm_sweep_leg_executions
         WHERE id = NEW.evm_sweep_leg_execution_id
           AND status = 'broadcast';
        IF NOT FOUND THEN
            RAISE EXCEPTION 'an attention case needs a broadcast leg'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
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

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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
    has_unresolved_reorg_case BOOLEAN;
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
     WHERE signed_transaction_intent_id = intent_id
       AND broadcast_attempt_id IS NOT NULL;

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
    ELSIF execution_status IN ('settled','reorg_pending') AND
          allocation_status = 'confirmed' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
               AND link.signed_transaction_intent_id = intent_id
        ) THEN
            RAISE EXCEPTION 'settled EVM sweep execution requires its canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'settled EVM sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        -- The transaction reached the chain either through an accepted send or
        -- through a reconciliation that observed the exact persisted bytes.
        IF NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'accepted'
        ) AND COALESCE(case_status, '') <> 'resolved' THEN
            RAISE EXCEPTION 'settled EVM sweep execution requires accepted or resolved send evidence'
                USING ERRCODE = '23514';
        END IF;
        -- Settlement and its reorg overlay are one fact, not two: a leg is
        -- settled only while no case disputes it, and reorg_pending only while
        -- one does.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_canonical_reorg_cases AS reorg
             WHERE reorg.evm_sweep_leg_execution_id = checked_execution_id
               AND reorg.status <> 'resolved'
        ) INTO has_unresolved_reorg_case;
        IF execution_status = 'reorg_pending' AND NOT has_unresolved_reorg_case THEN
            RAISE EXCEPTION 'reorg_pending EVM sweep execution requires an unresolved canonical reorg case'
                USING ERRCODE = '23514';
        END IF;
        IF execution_status = 'settled' AND has_unresolved_reorg_case THEN
            RAISE EXCEPTION 'settled EVM sweep execution cannot carry an unresolved canonical reorg case'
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
    ELSIF execution_status = 'operator_attention' THEN
        -- Parking is the state whose whole purpose is that a human decides what
        -- happened, so the schema deliberately does not constrain why the
        -- allocation sits where it does. What must still hold is that nothing is
        -- in flight: a started attempt on a parked execution would be a send
        -- that no worker owns.
        --
        -- Before this branch existed, every terminal-park arm the leg guard
        -- allowed — from signing, broadcast, reconciliation_required, and now
        -- reorg_pending — was unreachable for any execution that had reached a
        -- signed intent, because such a pairing fell through to the split-state
        -- exception below.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'EVM sweep execution parked for an operator cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'expired_unsent' AND
          allocation_status = 'expired_unsent' THEN
        -- The leg guard already proved the expiration passed with the bytes
        -- off-chain. What this barrier adds is that the evidence trail is
        -- consistent at commit: nothing in flight, and no settlement claim.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot carry a canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMIT;
