-- Rule: a payout's approval is recorded once, and only an approval queues a payout that waits for one.
-- Mechanism: re-check only, before the update.
-- Without it: a payout held for approval could be sent unapproved.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_approval() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.approval_reason IS DISTINCT FROM OLD.approval_reason OR NEW.usd_value IS DISTINCT FROM OLD.usd_value OR
       ((NEW.approved_by IS DISTINCT FROM OLD.approved_by OR NEW.approved_at IS DISTINCT FROM OLD.approved_at) AND
        NOT (OLD.status = 'needs_approval' AND NEW.status = 'queued')) THEN
        RAISE EXCEPTION 'a payout''s approval record is set once'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'needs_approval' AND NEW.status = 'queued' AND NEW.approved_by IS NULL THEN
        RAISE EXCEPTION 'only an approval queues a payout that waits for one'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_withdrawal_approval() IS
    'Rule: a payout''s approval is recorded once, and only an approval queues a payout that waits for one. '
    'Mechanism: re-check only, before the update. Without it: a payout held for approval could be sent unapproved.';

REVOKE ALL ON FUNCTION public.protect_withdrawal_approval() FROM PUBLIC;

-- Rule: a payout's approval is recorded once, and only an approval queues a payout that waits for one.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_approval.
-- Without it: a payout held for approval could be sent unapproved.
CREATE OR REPLACE TRIGGER withdrawals_approval_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_approval();
COMMENT ON TRIGGER withdrawals_approval_guard ON public.withdrawals IS
    'Rule: a payout''s approval is recorded once, and only an approval queues a payout that waits for one. '
    'Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_approval. Without it: a payout '
    'held for approval could be sent unapproved.';
