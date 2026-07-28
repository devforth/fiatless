BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 72 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Sessions before items, the order migrations 25 and 30 established. This body
-- is concatenated ahead of theirs in a full sweep rollback.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN ACCESS EXCLUSIVE MODE;

REVOKE UPDATE (attempt_count, last_attempt_at, failure_code)
    ON public.evm_sweep_items FROM fiatless_sweep_writer;

ALTER TABLE public.evm_sweep_items
    DROP CONSTRAINT ck_evm_sweep_items_attempt_evidence,
    DROP CONSTRAINT ck_evm_sweep_items_attempts,
    DROP COLUMN failure_code,
    DROP COLUMN last_attempt_at,
    DROP COLUMN max_attempts,
    DROP COLUMN attempt_count;

COMMIT;
