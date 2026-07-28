BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 89 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 89 — a scheduled task's health outlives the process that ran it.
--
-- # What was missing
--
-- `internal/tasks.runTask` logged "task starting" / "task completed" /
-- "task failed" and nothing else. Every fact an operator needs — when this lane
-- last succeeded, what it last failed with, whether it is running right now or
-- wedged past its own timeout — lived only in a log stream, which means:
--
--   * `/readyz` could not consult it, so a replica whose scanner task had died
--     kept answering "ready" and kept receiving traffic;
--   * a restart erased it, so the first question after a crash ("was this lane
--     healthy before?") had no answer at all;
--   * a lane that silently stops looks exactly like a lane with no work — the
--     failure mode this repository has already been bitten by five times.
--
-- # Why one row per task, not per process
--
-- The key is the task NAME. Replicas share the row, because the question that
-- matters to routing and to an alert is "is anything advancing this lane", not
-- "is this particular process advancing it": the durable lease, not the local
-- scheduler, decides which replica does the work. A single-replica deployment
-- gets the strict per-process answer for free, and the last writer's identity
-- is kept in `runner_id` so an operator can still see who reported.
--
-- The upgrade path, if replica-level attribution is ever needed, is to widen
-- the key to (task_name, runner_id) — which requires a stable runner id, or
-- rows accumulate one per restart forever.
--
-- # Why only recurring lanes are recorded here
--
-- `CreateWalletBackfillTask` schedules a one-shot job per wallet ADDRESS, at
-- runtime, forever. Keyed by task name, those would be one durable row per
-- wallet the deployment has ever created — an unbounded table, and a scrape
-- whose bounded series budget is spent on backfills instead of on the scanner
-- lanes. Their durable per-wallet evidence already exists in
-- `history_backfill_jobs`, which the scrape exports separately.
--
-- So `cycle_delay_seconds` is NOT NULL: a row here describes a recurring lane,
-- and the writer refuses to open one for anything else. The column stays
-- because it is what turns "no heartbeat for 900s" into a judgement — the
-- budget is derived from the lane's own cycle, not from a global constant.
--
-- # Why this table has no immutability trigger
--
-- Every other durable table here guards its identity because it is money
-- evidence. This is operational telemetry written by the process about itself:
-- it decides whether a replica takes traffic, never whether value moves. The
-- CHECKs below are the whole contract, and they exist so a half-written
-- heartbeat is refused rather than read as health.

CREATE TABLE public.task_health (
    task_name VARCHAR(255) PRIMARY KEY CHECK (btrim(task_name) <> ''),
    -- 'running' is the state between a start and its outcome. A row stuck in
    -- it for longer than timeout_seconds is the lease-health signal: the
    -- process that claimed this cycle never came back.
    state VARCHAR(16) NOT NULL CHECK (state IN ('running', 'succeeded', 'failed')),
    -- The lane's own cycle, which is what a staleness budget is measured
    -- against. NOT NULL: see "Why only recurring lanes are recorded here".
    cycle_delay_seconds INTEGER NOT NULL CHECK (cycle_delay_seconds > 0),
    timeout_seconds INTEGER NOT NULL CHECK (timeout_seconds > 0),
    runner_id VARCHAR(255) NOT NULL CHECK (btrim(runner_id) <> ''),
    last_started_at TIMESTAMPTZ(6) NOT NULL,
    last_success_at TIMESTAMPTZ(6),
    last_failure_at TIMESTAMPTZ(6),
    last_error TEXT,
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    run_count BIGINT NOT NULL DEFAULT 1 CHECK (run_count > 0),
    success_count BIGINT NOT NULL DEFAULT 0 CHECK (success_count >= 0),
    failure_count BIGINT NOT NULL DEFAULT 0 CHECK (failure_count >= 0),
    created_at TIMESTAMPTZ(6) NOT NULL,
    updated_at TIMESTAMPTZ(6) NOT NULL,
    -- A failure timestamp with no message is a failure an operator cannot act
    -- on, and a message with no timestamp is one they cannot place.
    CONSTRAINT ck_task_health_failure_evidence CHECK (
        (last_failure_at IS NULL AND last_error IS NULL) OR
        (last_failure_at IS NOT NULL AND last_error IS NOT NULL AND btrim(last_error) <> '')
    ),
    -- A terminal state must carry the evidence that produced it. Without this a
    -- write that set state without its timestamp would read as a healthy lane.
    CONSTRAINT ck_task_health_state_evidence CHECK (
        (state <> 'succeeded' OR last_success_at IS NOT NULL) AND
        (state <> 'failed' OR last_failure_at IS NOT NULL)
    ),
    CONSTRAINT ck_task_health_counts CHECK (success_count + failure_count <= run_count),
    CONSTRAINT ck_task_health_consecutive CHECK (consecutive_failures <= failure_count),
    CONSTRAINT ck_task_health_clock CHECK (
        updated_at >= created_at AND
        last_started_at >= created_at AND
        (last_success_at IS NULL OR last_success_at >= created_at) AND
        (last_failure_at IS NULL OR last_failure_at >= created_at)
    )
);

-- The readiness probe and the scrape both ask "which lanes are stale", which is
-- an ordered scan by heartbeat age.
CREATE INDEX idx_task_health_stale ON public.task_health (updated_at);

COMMENT ON TABLE public.task_health IS
    'Last start/success/failure and stuck-run evidence per RECURRING task name, shared by every replica; read by /readyz and the scrape. One-shot per-wallet jobs are tracked in history_backfill_jobs instead.';
COMMENT ON COLUMN public.task_health.runner_id IS
    'Identity of the process that wrote this row last. Attribution only; the key is the task name.';
COMMENT ON COLUMN public.task_health.consecutive_failures IS
    'Reset to zero by a success. A lane failing repeatedly is a provider or node problem, not a backlog.';

GRANT SELECT, INSERT, UPDATE ON public.task_health TO fiatless_runtime;
-- The back office reads it alongside the other operator views; it never writes.
GRANT SELECT ON public.task_health TO fiatless_admin;

-- The rest of the scrape, which was not readable at all.
--
-- /api/v1/metrics runs its queries on the application's own connection, as
-- fiatless_runtime, and one of them — the EVM sweep reconciliation cases —
-- had no SELECT grant. The collector fails the whole scrape rather than
-- serving a partial one (an absent backlog gauge reads as "backlog is zero"),
-- so that single missing grant meant a deployed process exported NO metrics at
-- all: every series above, every checkpoint age, every heartbeat. The failure
-- is invisible in tests that scrape as the schema owner, which is how it
-- survived.
--
-- Read-only, and only for the one relation the scrape names. The sweep lane's
-- writes stay with fiatless_sweep_writer.
GRANT SELECT ON public.evm_sweep_reconciliation_cases TO fiatless_runtime;

COMMIT;
