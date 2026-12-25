-- Rule: a payout's lease fence only grows and moves by one on each signing claim with its attempt; an attempt comes
--   back only by one, as its claim goes back to the queue, never with a send of that claim's own signing still open;
--   and a running lease keeps its owner and never shortens.
-- Mechanism: re-check only, before the update.
-- Without it: a stale worker could sign after losing its lease, or one write clear the attempts that end a payout.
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
    -- Go decides which claims get their attempt back. A signing that committed while the hand-back waited for this row
    -- is one Go did not see.
    IF NOT (OLD.status = 'queued' AND NEW.status = 'signing') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count AND NOT (
           OLD.status = 'signing' AND NEW.status = 'queued' AND
           NEW.attempt_count = OLD.attempt_count - 1 AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                 JOIN public.outbound_broadcast_attempts AS sent ON sent.signed_transaction_intent_id = intent.id
                WHERE intent.withdrawal_id = OLD.id
                  AND intent.withdrawal_fencing_token = OLD.lease_fencing_token
                  AND sent.status = 'started')) THEN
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
    'Rule: a payout''s lease fence only grows and moves by one on each signing claim with its attempt; an attempt '
    'comes back only by one, as its claim goes back to the queue, never with a send of that claim''s own signing '
    'still open; and a running lease keeps its owner and never shortens. Mechanism: re-check only, before the '
    'update. Without it: a stale worker could sign after losing its lease, or one write clear the attempts that end '
    'a payout.';

REVOKE ALL ON FUNCTION public.protect_withdrawal_lease_fence() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_lease_fence() TO fiatless_runtime;

-- Rule: a payout's lease fence only grows and moves by one on each signing claim with its attempt; an attempt comes
--   back only by one, as its claim goes back to the queue, never with a send of that claim's own signing still open;
--   and a running lease keeps its owner and never shortens.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_lease_fence.
-- Without it: a stale worker could sign after losing its lease, or one write clear the attempts that end a payout.
CREATE OR REPLACE TRIGGER withdrawals_lease_fence_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_lease_fence();
COMMENT ON TRIGGER withdrawals_lease_fence_guard ON public.withdrawals IS
    'Rule: a payout''s lease fence only grows and moves by one on each signing claim with its attempt; an attempt '
    'comes back only by one, as its claim goes back to the queue, never with a send of that claim''s own signing '
    'still open; and a running lease keeps its owner and never shortens. Mechanism: re-check only: BEFORE UPDATE '
    'row trigger running protect_withdrawal_lease_fence. Without it: a stale worker could sign after losing its '
    'lease, or one write clear the attempts that end a payout.';
