-- Rule: a broadcast attempt is never deleted, keeps its identity, moves only along its lifecycle and ends
--   immutable.
-- Mechanism: re-check only, before the update or delete.
-- Without it: the record of which signed bytes reached a node could be lost or rewritten.
CREATE OR REPLACE FUNCTION public.protect_outbound_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.attempt_number IS DISTINCT FROM OLD.attempt_number OR
       NEW.attempt_token IS DISTINCT FROM OLD.attempt_token OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.reconciliation_case_id IS DISTINCT FROM OLD.reconciliation_case_id OR
       NEW.reconciliation_fencing_token IS DISTINCT FROM OLD.reconciliation_fencing_token OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.worker_id IS DISTINCT FROM OLD.worker_id OR
       NEW.started_at IS DISTINCT FROM OLD.started_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status <> 'started' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal outbound broadcast attempts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND NEW.status IN ('accepted', 'rejected', 'ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid outbound broadcast attempt status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_outbound_broadcast_attempt() IS
    'Rule: a broadcast attempt is never deleted, keeps its identity, moves only along its lifecycle and ends '
    'immutable. Mechanism: re-check only, before the update or delete. Without it: the record of which signed bytes'
    ' reached a node could be lost or rewritten.';

REVOKE ALL ON FUNCTION public.protect_outbound_broadcast_attempt() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_outbound_broadcast_attempt() TO fiatless_runtime;

-- Rule: a broadcast attempt is never deleted, keeps its identity, moves only along its lifecycle and ends
--   immutable.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_outbound_broadcast_attempt.
-- Without it: the record of which signed bytes reached a node could be lost or rewritten.
CREATE OR REPLACE TRIGGER outbound_broadcast_attempts_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_broadcast_attempt();
COMMENT ON TRIGGER outbound_broadcast_attempts_identity_guard ON public.outbound_broadcast_attempts IS
    'Rule: a broadcast attempt is never deleted, keeps its identity, moves only along its lifecycle and ends '
    'immutable. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_outbound_broadcast_attempt. Without it: the record of which signed bytes reached a node could be lost '
    'or rewritten.';
