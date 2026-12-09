-- Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no
--   Bitcoin sweep run takes a lease; recovery's own match of a paid payout may still settle it.
-- Mechanism: re-check only, before the claim's update.
-- Without it: a restored database could sign again what the lost one already sent.
CREATE OR REPLACE FUNCTION public.hold_new_work_during_recovery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    claimed boolean;
    exhausted boolean := FALSE;
BEGIN
    IF TG_TABLE_NAME = 'withdrawals' THEN
        claimed := OLD.status = 'queued' AND NEW.status = 'signing';
        exhausted := NEW.status = 'failed' AND OLD.status <> 'failed' AND
                     COALESCE(NEW.failure_code, '') = 'attempts_exhausted';
    ELSE
        claimed := NEW.lease_fencing_token > OLD.lease_fencing_token;
    END IF;
    -- Nested, not ANDed: every other update of these rows reads nothing.
    IF NOT claimed AND NOT exhausted THEN
        RETURN NEW;
    END IF;
    IF NOT public.recovery_hold_open() THEN
        RETURN NEW;
    END IF;
    IF exhausted THEN
        RAISE EXCEPTION 'withdrawal % keeps its last attempt while a point-in-time recovery is open: recovery-match-payout settles it on a transfer that paid it, and its lane fails it once the recovery is accepted; run fiatless recovery-status',
            NEW.id
            USING ERRCODE = '55000';
    END IF;
    -- recovery-match-payout's own claim settles a payout the chain shows paid; it signs nothing.
    IF TG_TABLE_NAME = 'withdrawals' AND EXISTS (
        SELECT 1
          FROM public.recovery_outflow_decisions AS decision
          JOIN public.recovery_holds AS hold ON hold.id = decision.hold_id AND hold.accepted_at IS NULL
         WHERE decision.withdrawal_id = NEW.id) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% % waits while a point-in-time recovery is open: run fiatless recovery-status',
        TG_TABLE_NAME, NEW.id
        USING ERRCODE = '55000';
END;
$$;

COMMENT ON FUNCTION public.hold_new_work_during_recovery() IS
    'Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no '
    'Bitcoin sweep run takes a lease; recovery''s own match of a paid payout may still settle it. Mechanism: '
    're-check only, before the claim''s update. Without it: a restored database could sign again what the lost one '
    'already sent.';

REVOKE ALL ON FUNCTION public.hold_new_work_during_recovery() FROM PUBLIC;

-- Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no
--   Bitcoin sweep run takes a lease; recovery's own match of a paid payout may still settle it.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running hold_new_work_during_recovery.
-- Without it: a restored database could sign again what the lost one already sent.
CREATE OR REPLACE TRIGGER bitcoin_sweep_runs_recovery_hold BEFORE UPDATE ON public.bitcoin_sweep_runs FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();
COMMENT ON TRIGGER bitcoin_sweep_runs_recovery_hold ON public.bitcoin_sweep_runs IS
    'Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no '
    'Bitcoin sweep run takes a lease; recovery''s own match of a paid payout may still settle it. Mechanism: '
    're-check only: BEFORE UPDATE row trigger running hold_new_work_during_recovery. Without it: a restored '
    'database could sign again what the lost one already sent.';

-- Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no
--   Bitcoin sweep run takes a lease; recovery's own match of a paid payout may still settle it.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running hold_new_work_during_recovery.
-- Without it: a restored database could sign again what the lost one already sent.
CREATE OR REPLACE TRIGGER withdrawals_recovery_hold BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();
COMMENT ON TRIGGER withdrawals_recovery_hold ON public.withdrawals IS
    'Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no '
    'Bitcoin sweep run takes a lease; recovery''s own match of a paid payout may still settle it. Mechanism: '
    're-check only: BEFORE UPDATE row trigger running hold_new_work_during_recovery. Without it: a restored '
    'database could sign again what the lost one already sent.';
