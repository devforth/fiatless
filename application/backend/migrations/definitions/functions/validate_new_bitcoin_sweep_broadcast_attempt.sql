-- Rule: a Bitcoin sweep broadcast attempt opens only by the run's live claim, over an intent of its run with its
--   exact signed bytes.
-- Mechanism: row lock on the run, before the insert.
-- Without it: a send could be recorded that nothing could reproduce, or by a worker that lost its claim.
CREATE OR REPLACE FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    run_status TEXT;
    run_fence BIGINT;
    run_owner TEXT;
    run_blockchain UUID;
    intent_run UUID;
    intent_bytes BYTEA;
BEGIN
    IF NEW.status <> 'started' OR NEW.completed_at IS NOT NULL THEN
        RAISE EXCEPTION 'a new Bitcoin sweep broadcast attempt must start open'
            USING ERRCODE = '23514';
    END IF;

    SELECT status, lease_fencing_token, lease_owner, blockchain_id
      INTO run_status, run_fence, run_owner, run_blockchain
      FROM public.bitcoin_sweep_runs
     WHERE id = NEW.run_id
     FOR UPDATE;
    IF NOT FOUND OR run_status <> 'signing' OR
       run_fence IS DISTINCT FROM NEW.run_fencing_token OR
       run_owner IS DISTINCT FROM NEW.worker_id OR
       run_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt was created by a stale or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT run_id, signed_transaction_bytes
      INTO intent_run, intent_bytes
      FROM public.bitcoin_sweep_intents
     WHERE id = NEW.sweep_intent_id;
    IF NOT FOUND OR intent_run IS DISTINCT FROM NEW.run_id THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt names an intent of another run'
            USING ERRCODE = '23514';
    END IF;
    -- THE POINT OF THE ORDERING. An attempt says "these bytes were handed to a
    -- node". Opening one over an intent that never persisted its bytes would
    -- record a send nothing could ever reproduce, which is the state this
    -- migration exists to make unrepresentable.
    IF intent_bytes IS NULL THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt requires its intent''s exact signed bytes'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt() IS
    'Rule: a Bitcoin sweep broadcast attempt opens only by the run''s live claim, over an intent of its run with '
    'its exact signed bytes. Mechanism: row lock on the run, before the insert. Without it: a send could be '
    'recorded that nothing could reproduce, or by a worker that lost its claim.';

REVOKE ALL ON FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt() FROM PUBLIC;

-- Rule: a Bitcoin sweep broadcast attempt opens only by the run's live claim, over an intent of its run with its
--   exact signed bytes.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_bitcoin_sweep_broadcast_attempt.
-- Without it: a send could be recorded that nothing could reproduce, or by a worker that lost its claim.
CREATE OR REPLACE TRIGGER bitcoin_sweep_broadcast_attempts_insert_guard BEFORE INSERT ON public.bitcoin_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt();
COMMENT ON TRIGGER bitcoin_sweep_broadcast_attempts_insert_guard ON public.bitcoin_sweep_broadcast_attempts IS
    'Rule: a Bitcoin sweep broadcast attempt opens only by the run''s live claim, over an intent of its run with '
    'its exact signed bytes. Mechanism: row lock: BEFORE INSERT row trigger running '
    'validate_new_bitcoin_sweep_broadcast_attempt. Without it: a send could be recorded that nothing could '
    'reproduce, or by a worker that lost its claim.';
