BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 242 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A wallet's movements are counted for its address on its network as they land. No code of the api changes or locks a
-- wallet, and of its root only the last index and the history progress; a re-bind moves a treasury as the schema owner.
REVOKE UPDATE ON public.wallets, public.wallet_meta FROM fiatless_runtime;
GRANT UPDATE (last_index, history_sync_status, history_sync_failure_code, history_sync_failure_message,
              history_sync_completed_at, history_enrollment_attempts) ON public.wallet_meta TO fiatless_runtime;

COMMIT;
