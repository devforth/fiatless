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
