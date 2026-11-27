BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A network's automatic sweep opens a pass for an asset only once its newest pass started this long ago; NULL keeps
-- the lane's own tick. Sweep now ignores it.
ALTER TABLE public.chain_sweep_switches
    ADD COLUMN interval_minutes integer,
    ADD CONSTRAINT ck_chain_sweep_switches_interval
        CHECK (interval_minutes IS NULL OR (interval_minutes >= 1 AND interval_minutes <= 10080));

-- Fresh-only: outside EVM a deposit wallet is certified by its node's freshness probe, never by a walk. A walk's
-- certification is judged again, and the walk jobs still live stop, so 'completed' means fresh on every row.
UPDATE public.history_backfill_jobs AS job
   SET status = 'cancelled', completed_at = clock_timestamp(),
       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
       next_attempt_at = NULL,
       last_error = 'superseded by the freshness probe', last_error_at = clock_timestamp(),
       updated_at = clock_timestamp()
  FROM public.chain_runtime_identities AS identity
 WHERE identity.blockchain_id = job.blockchain_id AND identity.namespace <> 'eip155'
   AND job.deposit_wallet_id IS NOT NULL
   AND job.status NOT IN ('completed', 'failed', 'dead', 'cancelled');

UPDATE public.deposit_wallets AS wallet
   SET history_sync_status = 'pending',
       history_sync_failure_code = NULL, history_sync_failure_message = NULL,
       history_sync_failure_retryable = NULL, history_sync_completed_at = NULL,
       history_enrollment_attempts = 0, history_enrollment_error = NULL, history_enrollment_error_at = NULL,
       updated_at = clock_timestamp()
  FROM public.chain_runtime_identities AS identity
 WHERE identity.blockchain_id = wallet.blockchain_id AND identity.namespace <> 'eip155'
   AND wallet.status = 'active' AND wallet.history_sync_status <> 'pending';

-- The console seeds only missing roles, so an install's seeded operator takes the interval door's key here. A role an
-- administrator created or saved is theirs, and an empty one is the console's to fill at its start.
-- Sorted as the console stores grants (validateGrants: JavaScript's order, the C collation's).
UPDATE public.admin_roles AS role
   SET permissions = (SELECT jsonb_agg(granted.key ORDER BY granted.key COLLATE "C")
                        FROM jsonb_array_elements_text(role.permissions || '["custom:sweeps.interval"]'::jsonb)
                             AS granted(key))
 WHERE role.name = 'operator'
   AND jsonb_array_length(role.permissions) > 0
   AND NOT role.permissions @> '["custom:sweeps.interval"]'::jsonb
   AND NOT EXISTS (
       SELECT 1 FROM public.audit_events AS event
        WHERE event.target_type = 'admin_role' AND event.target_id = role.name
          AND event.action IN ('admin_console.admin_roles.create', 'admin_console.admin_roles.edit'));

COMMIT;
