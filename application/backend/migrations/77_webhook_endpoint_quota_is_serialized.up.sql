BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 77 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 77 — the webhook endpoint quota is serialized by the database.
--
-- # What was raceable
--
-- RegisterWebhookEndpoint counted active endpoints and then inserted:
--
--     SELECT count(*) FROM webhook_endpoints WHERE project_id = ? AND status = 'active'
--     ... INSERT INTO webhook_endpoints ...
--
-- Both statements ran inside one READ COMMITTED transaction, but nothing in
-- that transaction locked anything another session's insert would conflict
-- with. Two concurrent registrations at the limit therefore both read the same
-- count, both passed the check, and both inserted: the project ends up over
-- quota, permanently, with no error anywhere. The unique (project_id, url)
-- constraint does not help — the two requests carry different URLs.
--
-- A quota is a count, not a value, so no unique index can express it. The only
-- fix is to make the count and the insert mutually exclusive per project.
--
-- # Where the fix lives
--
-- In the database, on the table, so every writer is covered: this API handler,
-- a future AdminForth mutation, a CLI, or a psql session. A guard in Go would
-- only bind the one caller that remembers to take it.
--
-- The advisory lock key is derived from a FIXED string plus the project ID.
-- Never change that string: during a rolling deploy two versions would hash to
-- two different keys, the mutex would silently split, and the race this
-- migration closes would reopen for exactly as long as the rollout takes.
--
-- The lock is transaction-scoped, so it is released by COMMIT or ROLLBACK and
-- cannot be leaked by a crashed session. It is taken per project, so two
-- projects registering at the same time never wait on each other.

CREATE FUNCTION public.enforce_webhook_endpoint_quota()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
    -- Kept in step with maxWebhookEndpointsPerProject in
    -- internal/repositories/webhook_endpoints.go, where it is only a log
    -- message. This value is the authority.
    quota CONSTANT INTEGER := 20;
    active_count BIGINT;
BEGIN
    IF NEW.status <> 'active' THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(
        hashtextextended('fiatless:webhook_endpoint_quota:' || NEW.project_id::text, 0)
    );
    SELECT count(*) INTO active_count
      FROM public.webhook_endpoints
     WHERE project_id = NEW.project_id
       AND status = 'active';
    IF active_count >= quota THEN
        RAISE EXCEPTION
            'project % already has % active webhook endpoints (quota %)',
            NEW.project_id, active_count, quota
            USING ERRCODE = '54000';
    END IF;
    RETURN NEW;
END;
$$;

-- BEFORE INSERT, so the lock is held for the rest of the transaction and the
-- competing session blocks on it until this one commits or rolls back.
CREATE TRIGGER webhook_endpoints_quota_guard
BEFORE INSERT ON public.webhook_endpoints
FOR EACH ROW EXECUTE FUNCTION public.enforce_webhook_endpoint_quota();

COMMENT ON FUNCTION public.enforce_webhook_endpoint_quota() IS
    'Serializes the per-project active webhook endpoint quota with a transaction-scoped advisory lock. The lock key string is immutable.';

COMMIT;
