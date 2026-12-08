-- Rule: a history backfill job commits with its asset snapshot.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   validate_history_backfill_job_asset_snapshot.
-- Without it: a history walk could run with no record of which assets it covered.
CREATE CONSTRAINT TRIGGER history_backfill_jobs_require_assets AFTER INSERT OR UPDATE ON public.history_backfill_jobs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_history_backfill_job_asset_snapshot();
COMMENT ON TRIGGER history_backfill_jobs_require_assets ON public.history_backfill_jobs IS
    'Rule: a history backfill job commits with its asset snapshot. Mechanism: re-check only: AFTER INSERT or UPDATE'
    ' row trigger, deferred to commit, running validate_history_backfill_job_asset_snapshot. Without it: a history '
    'walk could run with no record of which assets it covered.';
