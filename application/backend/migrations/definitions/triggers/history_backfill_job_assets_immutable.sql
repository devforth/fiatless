-- Rule: history backfill job asset snapshots are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE TRIGGER history_backfill_job_assets_immutable BEFORE DELETE OR UPDATE ON public.history_backfill_job_assets FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('history backfill job asset snapshots are immutable');
COMMENT ON TRIGGER history_backfill_job_assets_immutable ON public.history_backfill_job_assets IS
    'Rule: history backfill job asset snapshots are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row '
    'trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';
