-- Rule: while a point-in-time recovery is open, no payout is claimed or failed for exhausted attempts and no
--   Bitcoin sweep run takes a lease.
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
        RAISE EXCEPTION 'withdrawal % keeps its last attempt while a point-in-time recovery is open: recovery-accept sends it to approval; run fiatless recovery-status',
            NEW.id
            USING ERRCODE = '55000';
    END IF;
    RAISE EXCEPTION '% % waits while a point-in-time recovery is open: run fiatless recovery-status',
        TG_TABLE_NAME, NEW.id
        USING ERRCODE = '55000';
END;
$$;

REVOKE ALL ON FUNCTION public.hold_new_work_during_recovery() FROM PUBLIC;

CREATE OR REPLACE TRIGGER bitcoin_sweep_runs_recovery_hold BEFORE UPDATE ON public.bitcoin_sweep_runs FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();

CREATE OR REPLACE TRIGGER withdrawals_recovery_hold BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();
