-- Rule: a payout's lease fence only grows, moves by one on each signing claim with its attempt, gives an attempt
--   back only on a code withdrawal_refund_codes names with its proof that nothing was sent, and a running lease
--   keeps its owner and never shortens.
-- Mechanism: re-check only, before the update.
-- Without it: a stale worker could sign after losing its lease, or a payout retry forever on refunded attempts.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_lease_fence() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.lease_fencing_token < OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token cannot decrease'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.last_attempt_at IS NULL THEN
            RAISE EXCEPTION 'a withdrawal signing claim must increment its fence/attempt and record attempt time exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token may change only when queued work is claimed for signing'
            USING ERRCODE = '23514';
    END IF;
    -- NULL, as a missing last_error makes it, is no proof of a refund. Each refunded code and what proves its
    -- claim sent nothing is a row of withdrawal_refund_codes.
    IF NOT (OLD.status = 'queued' AND NEW.status = 'signing') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count AND NOT COALESCE((
           OLD.status = 'signing' AND NEW.status = 'queued' AND
           NEW.attempt_count = OLD.attempt_count - 1 AND EXISTS (
               SELECT 1
                 FROM public.withdrawal_refund_codes AS refund
                WHERE refund.code = NEW.last_error
                  AND CASE refund.proof
                      WHEN 'nothing_signed' THEN NOT EXISTS (
                          SELECT 1
                            FROM public.signed_transaction_intents AS intent
                           WHERE intent.withdrawal_id = OLD.id
                             AND intent.withdrawal_fencing_token = OLD.lease_fencing_token)
                      -- This claim's own attempt re-sent an earlier claim's bytes and the node did not answer.
                      WHEN 'resend_unanswered' THEN EXISTS (
                          SELECT 1
                            FROM public.outbound_broadcast_attempts AS resent
                           WHERE resent.withdrawal_id = OLD.id
                             AND resent.withdrawal_fencing_token = OLD.lease_fencing_token
                             AND resent.safe_error_code = NEW.last_error) AND NOT EXISTS (
                          SELECT 1
                            FROM public.signed_transaction_intents AS intent
                           WHERE intent.withdrawal_id = OLD.id
                             AND intent.withdrawal_fencing_token = OLD.lease_fencing_token)
                      -- This claim's own send of a Bitcoin version, whichever claim signed it, recorded this refusal.
                      WHEN 'send_refused' THEN EXISTS (
                          SELECT 1
                            FROM public.outbound_broadcast_attempts AS sent
                            JOIN public.signed_transaction_intents AS intent
                              ON intent.id = sent.signed_transaction_intent_id
                           WHERE sent.withdrawal_id = OLD.id
                             AND sent.withdrawal_fencing_token = OLD.lease_fencing_token
                             AND sent.safe_error_code = NEW.last_error
                             AND intent.protocol = 'bitcoin')
                  END)), FALSE) THEN
        RAISE EXCEPTION 'withdrawal attempt count may change only on a fenced signing claim or a no-send refund'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'signing' AND NEW.status = 'signing' AND (
       NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
       NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
       NEW.lease_expires_at < OLD.lease_expires_at) THEN
        RAISE EXCEPTION 'running withdrawal lease ownership is fenced and expiry cannot decrease'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_withdrawal_lease_fence() IS
    'Rule: a payout''s lease fence only grows, moves by one on each signing claim with its attempt, gives an '
    'attempt back only on a code withdrawal_refund_codes names with its proof that nothing was sent, and a running '
    'lease keeps its owner and never shortens. Mechanism: re-check only, before the update. Without it: a stale '
    'worker could sign after losing its lease, or a payout retry forever on refunded attempts.';

REVOKE ALL ON FUNCTION public.protect_withdrawal_lease_fence() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_lease_fence() TO fiatless_runtime;

-- Rule: a payout's lease fence only grows, moves by one on each signing claim with its attempt, gives an attempt
--   back only on a code withdrawal_refund_codes names with its proof that nothing was sent, and a running lease
--   keeps its owner and never shortens.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_lease_fence.
-- Without it: a stale worker could sign after losing its lease, or a payout retry forever on refunded attempts.
CREATE OR REPLACE TRIGGER withdrawals_lease_fence_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_lease_fence();
COMMENT ON TRIGGER withdrawals_lease_fence_guard ON public.withdrawals IS
    'Rule: a payout''s lease fence only grows, moves by one on each signing claim with its attempt, gives an '
    'attempt back only on a code withdrawal_refund_codes names with its proof that nothing was sent, and a running '
    'lease keeps its owner and never shortens. Mechanism: re-check only: BEFORE UPDATE row trigger running '
    'protect_withdrawal_lease_fence. Without it: a stale worker could sign after losing its lease, or a payout '
    'retry forever on refunded attempts.';
