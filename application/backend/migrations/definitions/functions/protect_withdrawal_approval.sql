-- Rule: a payout's approval is recorded once, and only a person's approval in the console queues a payout that waits
--   for one: the approver is the person the console's audit row of approving this payout names, written since the
--   payout began to wait, and no payout is approved under the id of one a network's start-over removed.
-- Mechanism: re-check only, before the update; only the console writes admin_console audit rows.
-- Without it: a payout held for approval could be sent unapproved, by a writer with the runtime's password too.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_approval() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF (NEW.approved_by, NEW.approved_at) IS DISTINCT FROM (OLD.approved_by, OLD.approved_at) AND
       NOT (OLD.status = 'needs_approval' AND NEW.status = 'queued') AND
       -- Sent back to approval it loses the old one.
       NOT (NEW.status = 'needs_approval' AND NEW.approved_by IS NULL) THEN
        RAISE EXCEPTION 'a payout''s approval record is set once'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'needs_approval' AND NEW.status = 'queued' AND (NOT EXISTS (
           SELECT 1
             FROM public.audit_events AS decision
            WHERE decision.target_type = 'withdrawal' AND decision.target_id = NEW.id::text
              AND decision.action = 'admin_console.withdrawals.approve' AND decision.actor_type = 'admin_user'
              AND decision.actor_id = NEW.approved_by AND decision.occurred_at >= OLD.updated_at) OR EXISTS (
           -- The audit row outlives a payout its network's start-over removed: it approves no later row of that id.
           SELECT 1 FROM public.retired_payout_references AS removed WHERE removed.withdrawal_id = NEW.id)) THEN
        RAISE EXCEPTION 'only an approval queues a payout that waits for one'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

REVOKE ALL ON FUNCTION public.protect_withdrawal_approval() FROM PUBLIC;

CREATE OR REPLACE TRIGGER withdrawals_approval_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_approval();
