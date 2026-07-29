BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 107 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 107 — a console action names the human who took it.
--
-- # What was missing
--
-- The console had exactly two ways to change anything, and neither could say
-- who did it:
--
--   * network configuration went to the backend over a proxy holding a static
--     service key, so the only identity the backend could ever record was the
--     key's;
--   * `admin_users` create/edit/delete went straight to the table, and left
--     nothing behind at all.
--
-- `audit_events` has been append-only since migration 4 and had a writer only
-- in `internal/ops` — the CLI. Reviewing "who granted this account access" or
-- "who added this network" meant reading a container's stdout, if it had been
-- kept.
--
-- # Why the console writes its own row rather than asking the backend to
--
-- The console is the only place the authenticated human exists. Downstream of
-- the proxy there is a bearer token and nothing else, so an actor forwarded in
-- a header is a claim, not evidence. The row is therefore written by the
-- identity that knows the answer, before the change is attempted.
--
-- # Why this grant is not a hole
--
-- INSERT on an append-only table is the narrowest privilege that can produce
-- durable evidence: `fiatless_admin` can add a row and can never edit or delete
-- one (migration 4's `audit_events_append_only` trigger). What it must not be
-- able to do is FORGE — write a row that reads as a worker's, or as the audit
-- of an action it did not take, most dangerously the
-- `chain_sync_checkpoint.clear_halt` evidence that `fiatless clear-halt`
-- writes.
--
-- So the console's rows are confined to one namespace and one actor type, and
-- their timestamps come from the database. Everything outside that namespace
-- still requires the runtime role, which the console does not have.
--
-- This deliberately does NOT grant the console any write on
-- `outbound_reconciliation_cases`. Resolving a case is a transition of the
-- outbound money state machine; the console would be a second writer on it,
-- which is the thing migration 55 refused. The audited resolution is
-- `fiatless resolve-case`, running as the runtime role.

CREATE FUNCTION public.enforce_console_audit_namespace()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    -- Every other writer — the runtime, the CLI, a worker — is untouched. This
    -- constrains one identity, the one that gained INSERT below.
    IF current_user <> 'fiatless_admin' THEN
        RETURN NEW;
    END IF;

    IF NEW.actor_type <> 'admin_user' THEN
        RAISE EXCEPTION 'the console may only record admin_user actions, not %', NEW.actor_type
            USING ERRCODE = '42501';
    END IF;
    IF NEW.action !~ '^admin_console\.[a-z0-9_]+(\.[a-z0-9_]+)*$' THEN
        RAISE EXCEPTION 'the console may only record admin_console.* actions, not %', NEW.action
            USING ERRCODE = '42501';
    END IF;

    -- Read from the database, never from the admin container. The trail is
    -- ordered against rows written by other processes, and a skewed clock in
    -- one of them would interleave an incident's evidence wrongly.
    NEW.occurred_at := clock_timestamp();
    NEW.created_at := clock_timestamp();
    RETURN NEW;
END;
$$;

CREATE TRIGGER audit_events_console_namespace
BEFORE INSERT ON public.audit_events
FOR EACH ROW EXECUTE FUNCTION public.enforce_console_audit_namespace();

GRANT INSERT ON TABLE public.audit_events TO fiatless_admin;

COMMENT ON FUNCTION public.enforce_console_audit_namespace() IS
    'Confines fiatless_admin audit inserts to admin_user actors in the admin_console namespace, with database-stamped times.';

COMMIT;
