BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 61 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Refuse the rollback while any session has been completed.
--
-- Dropping the column makes every completed session open again. Two of them can
-- then occupy one asset, which the restored partial unique index cannot even be
-- rebuilt over; and where it can, the reopened session takes the asset's slot
-- back and sweeping for that asset stops forever with no error — the exact
-- defect this migration exists to remove. Drain the lane first.
DO $$
DECLARE
    completed_count BIGINT;
BEGIN
    SELECT count(*) INTO completed_count
      FROM public.evm_sweep_sessions
     WHERE completed_at IS NOT NULL;
    IF completed_count > 0 THEN
        RAISE EXCEPTION
            'cannot roll back migration 61: % completed EVM sweep sessions would reopen and reoccupy their assets',
            completed_count
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP INDEX public.uq_evm_sweep_sessions_active_asset;
CREATE UNIQUE INDEX uq_evm_sweep_sessions_active_asset
    ON public.evm_sweep_sessions (project_id, blockchain_id, chain_asset_id)
    WHERE status IN ('queued','planning','planned');

ALTER TABLE public.evm_sweep_sessions
    DROP CONSTRAINT ck_evm_sweep_sessions_completion,
    DROP COLUMN completed_at;

-- Migration 25's body, verbatim.
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep sessions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('failed','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep sessions are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NEW.status = 'cancelled' AND
       OLD.status NOT IN ('queued','planning','planned') THEN
        RAISE EXCEPTION 'invalid EVM sweep session cancellation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
