-- Rule: a Bitcoin sweep broadcast attempt opens only by the run's live claim, over an intent of its run with its
--   exact signed bytes.
-- Mechanism: row lock on the run, before the insert.
-- Without it: a send could be recorded that nothing could reproduce, or by a worker that lost its claim.
CREATE OR REPLACE FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.status <> 'started' OR NEW.completed_at IS NOT NULL THEN
        RAISE EXCEPTION 'a new Bitcoin sweep broadcast attempt must start open'
            USING ERRCODE = '23514';
    END IF;
    PERFORM 1
      FROM public.bitcoin_sweep_runs AS run
     WHERE run.id = NEW.run_id
       AND run.status = 'signing'
       AND run.lease_fencing_token = NEW.run_fencing_token
       AND run.lease_owner = NEW.worker_id
       AND run.blockchain_id = NEW.blockchain_id
       FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt was created by a stale or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.bitcoin_sweep_intents AS intent
         WHERE intent.id = NEW.sweep_intent_id
           AND intent.run_id = NEW.run_id
           AND intent.signed_transaction_bytes IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'a Bitcoin sweep broadcast attempt sends the exact signed bytes of an intent of its run'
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
