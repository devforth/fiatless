-- Migration 105 — the API-key table becomes the runtime authority, and the
-- inbound request rate gets a counter that is not per-replica.
--
-- # What this closes
--
-- `api_keys` has existed since migration 4 with expiry, revocation, revoked_by
-- and revocation_reason columns, and it has never had a writer. Every request
-- was authenticated against the static `API_AUTH_KEYS_JSON` environment
-- variable instead, so a compromised credential could only be withdrawn by
-- editing an environment and redeploying — and until that deploy landed, the
-- credential kept working. That is the whole audit finding.
--
-- Three things were missing before the table could be the authority:
--
--   1. a way to FIND a row from a presented credential. `key_hash` had no
--      index at all, and nothing stopped two rows carrying the same digest —
--      which would have made "is this credential revoked?" ambiguous, and
--      ambiguity on that question resolves in the attacker's favour. The
--      unique index is the correctness fix, not the performance one.
--   2. a durable per-key ceiling. A limit that lives in an environment
--      variable has exactly the problem this migration exists to fix: a noisy
--      or hostile client cannot be throttled without a deploy.
--   3. somewhere to count. See below.
--
-- # Why the counter lives in PostgreSQL
--
-- An in-process counter is per-replica: with N replicas behind a load
-- balancer a single client observes N x the configured limit, and the limit
-- an operator sets is not the limit anyone experiences. This deployment has
-- no Redis and adding one for a counter would be a new operational
-- dependency for a single integer. Every authenticated request already
-- touches this database to resolve its own credential, so the counter costs
-- one more statement on a connection that is already open.
--
-- The window is a FIXED minute, not a sliding one. A client that spends its
-- whole allowance at 10:00:59 and again at 10:01:00 briefly sees 2x the limit
-- inside one rolling minute. That is the documented ceiling of the cheap
-- algorithm; a sliding window needs per-request timestamps and a periodic
-- sweep to bound them, and nothing here justifies that yet.
--
-- One row per subject, rewritten when the window rolls — NOT one row per
-- subject per minute. A per-window row would need a janitor to stop 1440
-- rows/subject/day accumulating forever, and a janitor that stops running is
-- a table that fills a disk silently.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 105 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- One digest, one identity. Without UNIQUE, a second row carrying the same
-- digest could leave the revoked one unread and the credential alive.
CREATE UNIQUE INDEX uq_api_keys_key_hash ON api_keys (key_hash);

ALTER TABLE api_keys
    ADD COLUMN rate_limit_per_minute INTEGER NOT NULL DEFAULT 600,
    ADD CONSTRAINT ck_api_keys_rate_limit CHECK (rate_limit_per_minute > 0);

ALTER TABLE projects
    ADD COLUMN rate_limit_per_minute INTEGER NOT NULL DEFAULT 1200,
    ADD CONSTRAINT ck_projects_rate_limit CHECK (rate_limit_per_minute > 0);

-- subject_id is TEXT, not UUID, on purpose: a deployment that has not yet
-- migrated off API_AUTH_KEYS_JSON authenticates keys whose identifier is the
-- operator-chosen string in that JSON, and those requests must be counted too.
-- The counter is not evidence and carries no foreign key: it is derived state
-- that may be truncated at any time without losing anything.
CREATE TABLE api_rate_limit_counters (
    subject_type VARCHAR(16) NOT NULL CHECK (subject_type IN ('api_key', 'project')),
    subject_id VARCHAR(128) NOT NULL CHECK (btrim(subject_id) <> ''),
    window_start TIMESTAMPTZ(6) NOT NULL,
    request_count BIGINT NOT NULL CHECK (request_count > 0),
    PRIMARY KEY (subject_type, subject_id)
);

-- The runtime is the only writer. Without this GRANT the limiter would fail
-- on every request under the real application role while passing every test
-- that connects as the schema owner.
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE api_rate_limit_counters TO fiatless_runtime;

COMMENT ON COLUMN api_keys.rate_limit_per_minute IS
    'Durable per-key inbound request ceiling. Changing it takes effect on the next request, without a restart.';
COMMENT ON COLUMN projects.rate_limit_per_minute IS
    'Durable per-project inbound request ceiling, shared by every key the project owns.';
COMMENT ON TABLE api_rate_limit_counters IS
    'Fixed one-minute request counters shared by every replica. Derived state: safe to truncate.';

COMMIT;
