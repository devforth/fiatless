-- Rule: a history backfill job keeps its identity, freezes its upper boundary once captured and ends immutable.
-- Mechanism: re-check only, before the update.
-- Without it: a history walk could change the range it promised to cover.
CREATE OR REPLACE FUNCTION public.protect_history_backfill_job_identity() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF OLD.status IN ('completed', 'failed', 'cancelled') THEN
        RAISE EXCEPTION 'terminal history backfill jobs are immutable; create a new generation'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.stream IS DISTINCT FROM OLD.stream OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'history backfill job identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.frozen_upper_boundary IS NOT NULL AND
       NEW.frozen_upper_boundary IS DISTINCT FROM OLD.frozen_upper_boundary THEN
        RAISE EXCEPTION 'history backfill upper boundary is frozen once captured'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_history_backfill_job_identity() IS
    'Rule: a history backfill job keeps its identity, freezes its upper boundary once captured and ends immutable. '
    'Mechanism: re-check only, before the update. Without it: a history walk could change the range it promised to '
    'cover.';

REVOKE ALL ON FUNCTION public.protect_history_backfill_job_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_history_backfill_job_identity() TO fiatless_runtime;

-- Rule: a history backfill job keeps its identity, freezes its upper boundary once captured and ends immutable.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_history_backfill_job_identity.
-- Without it: a history walk could change the range it promised to cover.
CREATE OR REPLACE TRIGGER history_backfill_jobs_identity_immutable BEFORE UPDATE ON public.history_backfill_jobs FOR EACH ROW EXECUTE FUNCTION public.protect_history_backfill_job_identity();
COMMENT ON TRIGGER history_backfill_jobs_identity_immutable ON public.history_backfill_jobs IS
    'Rule: a history backfill job keeps its identity, freezes its upper boundary once captured and ends immutable. '
    'Mechanism: re-check only: BEFORE UPDATE row trigger running protect_history_backfill_job_identity. Without it:'
    ' a history walk could change the range it promised to cover.';
