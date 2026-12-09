-- Rule: a broadcast attempt is opened only by the live claim that signed its intent, or the reconciliation claim
--   that runs it, under the intent's fence.
-- Mechanism: row lock on the payout or the reconciliation case, before the insert.
-- Without it: a worker that lost its lease could send bytes another worker owns.
CREATE OR REPLACE FUNCTION public.validate_new_outbound_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_status text;
    current_fence BIGINT;
    current_owner text;
    current_lease_expires_at TIMESTAMPTZ;
    intent_fence BIGINT;
    intent_protocol TEXT;
BEGIN
    SELECT withdrawal_fencing_token, protocol
      INTO intent_fence, intent_protocol
      FROM public.signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND withdrawal_id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR (intent_fence IS DISTINCT FROM NEW.withdrawal_fencing_token AND intent_protocol <> 'bitcoin') THEN
        RAISE EXCEPTION 'broadcast attempt fencing token must match its immutable signed intent'
            USING ERRCODE = '40001';
    END IF;

    IF NEW.reconciliation_case_id IS NULL AND
       NEW.reconciliation_fencing_token IS NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner, current_lease_expires_at
          FROM public.withdrawals
         WHERE id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'signing' OR
           current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'broadcast attempt was created by a stale, expired, or non-signing worker'
                USING ERRCODE = '40001';
        END IF;
    ELSIF NEW.reconciliation_case_id IS NOT NULL AND
          NEW.reconciliation_fencing_token IS NOT NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner, current_lease_expires_at
          FROM public.outbound_reconciliation_cases
         WHERE id = NEW.reconciliation_case_id
           AND signed_transaction_intent_id = NEW.signed_transaction_intent_id
           AND withdrawal_id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'running' OR
           current_fence IS DISTINCT FROM NEW.reconciliation_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'broadcast attempt was created by a stale, expired, or non-running reconciliation worker'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        RAISE EXCEPTION 'broadcast attempt reconciliation ownership must be wholly null or wholly present'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_outbound_broadcast_attempt() IS
    'Rule: a broadcast attempt is opened only by the live claim that signed its intent, or the reconciliation claim'
    ' that runs it, under the intent''s fence. Mechanism: row lock on the payout or the reconciliation case, before'
    ' the insert. Without it: a worker that lost its lease could send bytes another worker owns.';

REVOKE ALL ON FUNCTION public.validate_new_outbound_broadcast_attempt() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_broadcast_attempt() TO fiatless_runtime;

-- Rule: a broadcast attempt is opened only by the live claim that signed its intent, or the reconciliation claim
--   that runs it, under the intent's fence.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_outbound_broadcast_attempt.
-- Without it: a worker that lost its lease could send bytes another worker owns.
CREATE OR REPLACE TRIGGER outbound_broadcast_attempts_insert_guard BEFORE INSERT ON public.outbound_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_broadcast_attempt();
COMMENT ON TRIGGER outbound_broadcast_attempts_insert_guard ON public.outbound_broadcast_attempts IS
    'Rule: a broadcast attempt is opened only by the live claim that signed its intent, or the reconciliation claim'
    ' that runs it, under the intent''s fence. Mechanism: row lock: BEFORE INSERT row trigger running '
    'validate_new_outbound_broadcast_attempt. Without it: a worker that lost its lease could send bytes another '
    'worker owns.';
