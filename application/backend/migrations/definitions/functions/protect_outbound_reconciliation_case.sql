-- Rule: a reconciliation case is never deleted, keeps its identity and evidence, is claimed under a fence, spends an
--   attempt only on a fenced claim and gets it back only by one, as that claim goes back to retry, and an operator
--   resolves it only with an audit event.
-- Mechanism: re-check only, before the update or delete.
-- Without it: a stale worker could resolve a case another holds, or an operator close it unaudited.
CREATE OR REPLACE FUNCTION public.protect_outbound_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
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
    IF NOT (OLD.status IN ('pending', 'retry') AND NEW.status = 'running') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count AND
       NOT (OLD.status = 'running' AND NEW.status = 'retry' AND NEW.attempt_count = OLD.attempt_count - 1) THEN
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
    IF OLD.status = 'operator_attention' AND NEW.status IN ('resolved', 'cancelled') THEN
        IF NEW.resolution_audit_event_id IS NULL THEN
            RAISE EXCEPTION 'operator reconciliation resolution requires an audit event'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_outbound_reconciliation_case() IS
    'Rule: a reconciliation case is never deleted, keeps its identity and evidence, is claimed under a fence, '
    'spends an attempt only on a fenced claim and gets it back only by one, as that claim goes back to retry, and '
    'an operator resolves it only with an audit event. Mechanism: re-check only, before the update or delete. '
    'Without it: a stale worker could resolve a case another holds, or an operator close it unaudited.';

REVOKE ALL ON FUNCTION public.protect_outbound_reconciliation_case() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_outbound_reconciliation_case() TO fiatless_runtime;

-- Rule: a reconciliation case is never deleted, keeps its identity and evidence, is claimed under a fence, spends an
--   attempt only on a fenced claim and gets it back only by one, as that claim goes back to retry, and an operator
--   resolves it only with an audit event.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_outbound_reconciliation_case.
-- Without it: a stale worker could resolve a case another holds, or an operator close it unaudited.
CREATE OR REPLACE TRIGGER outbound_reconciliation_cases_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_reconciliation_case();
COMMENT ON TRIGGER outbound_reconciliation_cases_identity_guard ON public.outbound_reconciliation_cases IS
    'Rule: a reconciliation case is never deleted, keeps its identity and evidence, is claimed under a fence, '
    'spends an attempt only on a fenced claim and gets it back only by one, as that claim goes back to retry, and '
    'an operator resolves it only with an audit event. Mechanism: re-check only: BEFORE DELETE or UPDATE row '
    'trigger running protect_outbound_reconciliation_case. Without it: a stale worker could resolve a case another '
    'holds, or an operator close it unaudited.';
