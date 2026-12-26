BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 240 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Since migration 233 a CHECK holds every account active. The CHECKs and the index on these columns go with them.
-- fiatless_runtime keeps its UPDATE right although nothing updates an account: SELECT ... FOR UPDATE needs it, and
-- that row lock is what lets no two payouts spend one balance.
ALTER TABLE public.ledger_accounts
    DROP COLUMN status,
    DROP COLUMN status_reason_code,
    DROP COLUMN lock_version;

COMMIT;
