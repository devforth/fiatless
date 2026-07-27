BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 30 downgrade must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Downgrade refuses while any reorg evidence exists. A canonical reorg case is
-- the only record that a settled sweep was orphaned; dropping it would silently
-- restore a `settled` leg describing a transaction that is not on the chain.
-- Locks are taken session-first, matching migrations 27 and 28, so a concurrent
-- sweep transaction cannot deadlock against this one.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_leg_executions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.project_asset_accounts IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_canonical_reorg_cases IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_canonical_reorg_account_fences IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.evm_sweep_canonical_reorg_cases) THEN
        RAISE EXCEPTION 'refusing to drop EVM sweep canonical reorg safety while cases exist'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_canonical_reorg_account_fences) THEN
        RAISE EXCEPTION 'refusing to drop EVM sweep canonical reorg safety while account fences exist'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_leg_executions WHERE status = 'reorg_pending'
    ) THEN
        RAISE EXCEPTION 'refusing to drop EVM sweep canonical reorg safety while a leg is reorg_pending'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.project_asset_accounts
         WHERE status_reason_code = 'evm_sweep_canonical_reorg'
    ) THEN
        RAISE EXCEPTION 'refusing to drop EVM sweep canonical reorg safety while an account is fenced for it'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER evm_sweep_canonical_reorg_cases_fence_guard
    ON public.evm_sweep_canonical_reorg_cases;
DROP FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences();

DROP TRIGGER evm_sweep_canonical_reorg_account_fences_immutable
    ON public.evm_sweep_canonical_reorg_account_fences;
DROP FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation();

DROP TRIGGER evm_sweep_canonical_reorg_account_fences_insert_guard
    ON public.evm_sweep_canonical_reorg_account_fences;
DROP FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence();

DROP TABLE public.evm_sweep_canonical_reorg_account_fences;

DROP TRIGGER evm_sweep_canonical_reorg_cases_identity_guard
    ON public.evm_sweep_canonical_reorg_cases;
DROP FUNCTION public.protect_evm_sweep_canonical_reorg_case();

DROP TRIGGER evm_sweep_canonical_reorg_cases_insert_guard
    ON public.evm_sweep_canonical_reorg_cases;
DROP FUNCTION public.validate_new_evm_sweep_canonical_reorg_case();

DROP TABLE public.evm_sweep_canonical_reorg_cases;

ALTER TABLE public.evm_sweep_leg_executions
    DROP CONSTRAINT ck_evm_sweep_leg_executions_status,
    ADD CONSTRAINT ck_evm_sweep_leg_executions_status CHECK (status IN (
        'queued','signing','broadcast','reconciliation_required',
        'settled','failed','operator_attention','cancelled'
    ));

-- Restore migration 28's guard and barriers verbatim.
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
    IF OLD.status IN ('settled','failed','operator_attention','cancelled') AND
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
         NEW.status IN ('settled','reconciliation_required','operator_attention')) OR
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
                NULL; -- A live owner may only extend, never shorten, its lease.
            ELSIF NOT has_nonce_allocation AND
                  OLD.lease_expires_at <= clock_timestamp() AND
                  NEW.lease_fencing_token = OLD.lease_fencing_token + 1 AND
                  NEW.attempt_count = OLD.attempt_count + 1 AND
                  NEW.lease_acquired_at >= OLD.lease_expires_at AND
                  NEW.lease_expires_at > NEW.lease_acquired_at AND
                  NEW.last_attempt_at IS NOT DISTINCT FROM NEW.lease_acquired_at AND
                  NEW.updated_at >= NEW.lease_acquired_at THEN
                NULL; -- An expired, evidence-free preparation may be reclaimed.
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

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(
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
    ELSIF execution_status = 'settled' AND allocation_status = 'confirmed' THEN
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

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_execution_parent_consistency(
    checked_session_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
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
                   execution.status = 'settled' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'consumed'
                   )
               ) OR (
                   execution.status NOT IN ('cancelled','settled') AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                   )
               ) OR (
                   execution.status <> 'settled' AND
                   (session.status <> 'planned' OR
                    item.status <> 'reserved' OR
                    reservation.status <> 'active') AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMIT;
