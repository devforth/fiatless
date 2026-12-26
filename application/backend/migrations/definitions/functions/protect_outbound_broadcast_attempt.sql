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
    IF (NEW.id, NEW.signed_transaction_intent_id, NEW.withdrawal_id, NEW.blockchain_id, NEW.attempt_number,
        NEW.attempt_token, NEW.withdrawal_fencing_token, NEW.reconciliation_case_id,
        NEW.reconciliation_fencing_token, NEW.provider, NEW.worker_id, NEW.started_at, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.signed_transaction_intent_id, OLD.withdrawal_id, OLD.blockchain_id, OLD.attempt_number,
        OLD.attempt_token, OLD.withdrawal_fencing_token, OLD.reconciliation_case_id,
        OLD.reconciliation_fencing_token, OLD.provider, OLD.worker_id, OLD.started_at, OLD.created_at) THEN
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
