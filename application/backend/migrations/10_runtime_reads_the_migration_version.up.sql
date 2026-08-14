BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 10 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 10 — the API may read the schema version it is running against.
--
-- THE DEFECT
--
-- readiness.checkSchema (internal/server/readiness.go) asks pg_catalog whether
-- public.schema_migrations exists and, when it does, runs
--
--     SELECT version, dirty FROM public.schema_migrations
--
-- over the API's pool, which connects as fiatless_runtime. That role has never
-- held SELECT on that table. The catalog probe returns 1 on every database this
-- repository provisions — `migrate up` creates the table before it applies
-- anything — so the branch is always entered, the query always fails with
-- 42501, and the failure routes logAndFail -> checkFailed -> readinessDegraded
-- -> HTTP 503. /readyz is the service healthcheck. A stack provisioned by this
-- repository's own scripts therefore never becomes healthy, and the defect
-- predates the compact baseline: all 81 up-migrations of the audited stream lack
-- the grant too.
--
-- WHY THE GRANT HAS TO BE HERE
--
-- Nothing else in the repository can issue it. golang-migrate creates
-- schema_migrations itself, outside the tracked schema — owner
-- fiatless_schema_owner, relacl NULL — and no migration has ever named it except
-- as a carve-out in two rollback guards. bootstrap-db-roles.sh cannot do it
-- either: deploy/init-db.sh runs that script BEFORE `migrate`, so the relation
-- does not exist yet. A migration is the one moment where the table exists and
-- the session is its owner, which is what makes the GRANT legal at all.
--
-- WHY NOT ALTER DEFAULT PRIVILEGES
--
-- `ALTER DEFAULT PRIVILEGES ... GRANT SELECT ON TABLES` would fix this line and
-- open six others: admin_users, and the five sweep tables fiatless_runtime is
-- deliberately kept out of — evm_sweep_broadcast_attempts,
-- evm_sweep_fee_reservations, evm_sweep_leg_executions,
-- evm_sweep_nonce_allocations, evm_sweep_signed_transaction_intents. One
-- relation, one role, one privilege, so the blast radius is the one row of ACL
-- this defect needs.
--
-- SELECT AND NOT MORE. A runtime that could UPDATE this table could rewrite the
-- version readiness compares against schemahead.Version, which would turn the
-- one check that catches a half-applied upgrade into a check of a number the
-- checked process itself wrote.
GRANT SELECT ON TABLE public.schema_migrations TO fiatless_runtime;

-- The GRANT above is a statement of intent; these are the checks that make it a
-- fact before the transaction commits.
--
-- The first is not a restatement of the line above it. `GRANT` succeeds against
-- whatever `public.schema_migrations` resolves to and whatever privileges
-- fiatless_runtime already carried; this asks the privilege system the same
-- question readiness asks, about the same role, and refuses the migration if the
-- answer is still no. A migration that claimed to repair readiness and did not
-- is worse than one that failed loudly, because the 503 it leaves behind now
-- looks like a different bug.
--
-- The second refuses a write privilege arriving from anywhere — an operator's
-- earlier GRANT ALL, a role membership — rather than only from this file.
DO $proof$
BEGIN
    IF NOT has_table_privilege('fiatless_runtime', 'public.schema_migrations', 'SELECT') THEN
        RAISE EXCEPTION
            'fiatless_runtime still cannot SELECT public.schema_migrations; readiness stays at 503'
            USING ERRCODE = '42501';
    END IF;

    IF has_table_privilege('fiatless_runtime', 'public.schema_migrations', 'INSERT')
        OR has_table_privilege('fiatless_runtime', 'public.schema_migrations', 'UPDATE')
        OR has_table_privilege('fiatless_runtime', 'public.schema_migrations', 'DELETE')
        OR has_table_privilege('fiatless_runtime', 'public.schema_migrations', 'TRUNCATE') THEN
        RAISE EXCEPTION
            'fiatless_runtime can write public.schema_migrations; the version readiness '
            'compares against the shipped head would be one the checked process can forge'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
