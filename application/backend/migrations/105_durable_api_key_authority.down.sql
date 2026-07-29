-- Migration 105 down — the API-key table stops being the authority.
--
-- It REFUSES when any durable API key exists. Dropping the digest's unique
-- index and the rate-limit columns is harmless on its own, but the runtime
-- that ships with this schema reads `api_keys` first and falls back to
-- `API_AUTH_KEYS_JSON` only when no row matches. Rolling back with live rows
-- present means every credential an operator issued through
-- `fiatless create-api-key` — and every revocation they recorded — silently
-- stops being consulted: the revoked ones come back to life if they are also
-- in the environment variable, and the rest stop working. Neither outcome is
-- something a rollback should decide on an operator's behalf.
--
-- The escape hatch is deliberate and auditable: revoke the durable keys, then
-- delete them, then roll back.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 105 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

DO $$
DECLARE
    key_count BIGINT;
BEGIN
    SELECT count(*) INTO key_count FROM public.api_keys;
    IF key_count > 0 THEN
        RAISE EXCEPTION 'refusing to downgrade: % durable API keys exist and would stop being consulted', key_count
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TABLE IF EXISTS api_rate_limit_counters;

ALTER TABLE projects
    DROP CONSTRAINT IF EXISTS ck_projects_rate_limit,
    DROP COLUMN IF EXISTS rate_limit_per_minute;

ALTER TABLE api_keys
    DROP CONSTRAINT IF EXISTS ck_api_keys_rate_limit,
    DROP COLUMN IF EXISTS rate_limit_per_minute;

DROP INDEX IF EXISTS uq_api_keys_key_hash;

COMMIT;
