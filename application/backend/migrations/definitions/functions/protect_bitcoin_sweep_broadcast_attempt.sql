-- Rule: a Bitcoin sweep broadcast attempt is never deleted, keeps its identity and moves only along its lifecycle.
-- Mechanism: re-check only, before the update or delete.
-- Without it: the record of which consolidation bytes reached a node could be lost or rewritten.
CREATE OR REPLACE FUNCTION public.protect_bitcoin_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF (NEW.id, NEW.run_id, NEW.sweep_intent_id, NEW.blockchain_id, NEW.attempt_token, NEW.run_fencing_token,
        NEW.provider, NEW.worker_id, NEW.started_at, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.run_id, OLD.sweep_intent_id, OLD.blockchain_id, OLD.attempt_token, OLD.run_fencing_token,
        OLD.provider, OLD.worker_id, OLD.started_at, OLD.created_at) THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND NEW.status IN ('accepted', 'rejected', 'ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid Bitcoin sweep broadcast attempt status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_bitcoin_sweep_broadcast_attempt() IS
    'Rule: a Bitcoin sweep broadcast attempt is never deleted, keeps its identity and moves only along its '
    'lifecycle. Mechanism: re-check only, before the update or delete. Without it: the record of which '
    'consolidation bytes reached a node could be lost or rewritten.';

REVOKE ALL ON FUNCTION public.protect_bitcoin_sweep_broadcast_attempt() FROM PUBLIC;

-- Rule: a Bitcoin sweep broadcast attempt is never deleted, keeps its identity and moves only along its lifecycle.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_bitcoin_sweep_broadcast_attempt.
-- Without it: the record of which consolidation bytes reached a node could be lost or rewritten.
CREATE OR REPLACE TRIGGER bitcoin_sweep_broadcast_attempts_identity_guard BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_sweep_broadcast_attempt();
COMMENT ON TRIGGER bitcoin_sweep_broadcast_attempts_identity_guard ON public.bitcoin_sweep_broadcast_attempts IS
    'Rule: a Bitcoin sweep broadcast attempt is never deleted, keeps its identity and moves only along its '
    'lifecycle. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_bitcoin_sweep_broadcast_attempt. Without it: the record of which consolidation bytes reached a node '
    'could be lost or rewritten.';
