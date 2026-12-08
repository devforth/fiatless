-- Rule: a history backfill job keeps its identity, freezes its upper boundary once captured and ends immutable.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_history_backfill_job_identity.
-- Without it: a history walk could change the range it promised to cover.
CREATE TRIGGER history_backfill_jobs_identity_immutable BEFORE UPDATE ON public.history_backfill_jobs FOR EACH ROW EXECUTE FUNCTION public.protect_history_backfill_job_identity();
COMMENT ON TRIGGER history_backfill_jobs_identity_immutable ON public.history_backfill_jobs IS
    'Rule: a history backfill job keeps its identity, freezes its upper boundary once captured and ends immutable. '
    'Mechanism: re-check only: BEFORE UPDATE row trigger running protect_history_backfill_job_identity. Without it:'
    ' a history walk could change the range it promised to cover.';
