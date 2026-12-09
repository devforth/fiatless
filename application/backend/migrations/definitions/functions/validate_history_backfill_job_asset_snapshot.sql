-- Rule: a history backfill job commits with its asset snapshot.
-- Mechanism: re-check only, deferred to commit.
-- Without it: a history walk could run with no record of which assets it covered.
CREATE OR REPLACE FUNCTION public.validate_history_backfill_job_asset_snapshot() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM public.history_backfill_job_assets snapshot
        WHERE snapshot.history_backfill_job_id = NEW.id
    ) THEN
        RAISE EXCEPTION 'history backfill job % has no immutable asset snapshot', NEW.id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_history_backfill_job_asset_snapshot() IS
    'Rule: a history backfill job commits with its asset snapshot. Mechanism: re-check only, deferred to commit. '
    'Without it: a history walk could run with no record of which assets it covered.';

REVOKE ALL ON FUNCTION public.validate_history_backfill_job_asset_snapshot() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_history_backfill_job_asset_snapshot() TO fiatless_runtime;

-- Rule: a history backfill job commits with its asset snapshot.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   validate_history_backfill_job_asset_snapshot.
-- Without it: a history walk could run with no record of which assets it covered.
DROP TRIGGER IF EXISTS history_backfill_jobs_require_assets ON public.history_backfill_jobs;
CREATE CONSTRAINT TRIGGER history_backfill_jobs_require_assets AFTER INSERT OR UPDATE ON public.history_backfill_jobs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_history_backfill_job_asset_snapshot();
COMMENT ON TRIGGER history_backfill_jobs_require_assets ON public.history_backfill_jobs IS
    'Rule: a history backfill job commits with its asset snapshot. Mechanism: re-check only: AFTER INSERT or UPDATE'
    ' row trigger, deferred to commit, running validate_history_backfill_job_asset_snapshot. Without it: a history '
    'walk could run with no record of which assets it covered.';
