# PostgreSQL role cutover runbook

This runbook moves an existing Fiatless database from a shared owner credential
to the fixed role boundary. It is a production change, not authorization to enable
EVM sweeping or mainnet.

> **A fresh v1 install does not need this runbook.** G0 replaced the 81-version
> pre-v1 migration stream with an eight-version baseline, and that baseline
> establishes the role boundary as part of version 8 — there is no separate cutover
> to perform and no "migration 24" to apply. What follows applies only to a database
> that was provisioned under the pre-v1 stream and predates the boundary. The
> required identities, the inventory steps and the verification below are still the
> authority on WHAT the boundary is; only the "apply migration 24" step changes.

`application/deploy/bootstrap-db-roles.sh` is **local/demo only**. It resets
passwords and transfers public-object ownership automatically. Never run it
against a production cluster, even with its guard overridden.

## Required identities

Provision these exact roles outside application migrations:

| Role | Login | Purpose |
| --- | --- | --- |
| `fiatless_schema_owner` | yes | Owns the database and `public` objects; runs migrations only |
| `fiatless_runtime` | yes | Main API/backend |
| `fiatless_admin` | yes | AdminForth |
| `fiatless_sweep_writer` | no | Dormant sweep-planning capability role |

All four roles must be `NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE
NOREPLICATION NOBYPASSRLS`. Before the boundary is applied, none may grant or receive a
role membership. Migration 24 verifies these properties and aborts atomically
if they are wrong.

Use separate, randomly generated credentials for the three login roles. Store
them under separate secret-manager policies; never put them in SQL files,
shell history, image layers, tickets, or logs. The API must receive only the
runtime credential, AdminForth only the admin credential, and the one-shot
migration job only the schema-owner credential.

## 1. Prepare and inventory

1. Open a reviewed change with a maintenance window, database/operator owner,
   application owner, rollback owner, and incident channel.
2. Take an encrypted, restorable database backup and retain the exact server
   version, extensions, globals/roles, and configuration needed to restore it.
   Prove the backup with `pg_restore --list` and a restore rehearsal in an
   isolated database before the cutover.
3. Record the current database and `public` schema owners, every public
   relation/sequence/view/routine/domain/enum/composite owner, role memberships,
   explicit/default ACLs, and active sessions. Also inventory every object the
   legacy owner owns in every database in the cluster.
4. Confirm that no unrelated application depends on the legacy Fiatless role.
   Do not use `REASSIGN OWNED` until a cluster-wide inventory proves that the
   old role is dedicated to Fiatless; it can affect more than the intended
   public objects.
5. Capture redacted before-state evidence using `\du+`, `\l+`, `\dn+`, `\dp`,
   `\df+`, and `\ddp`. Never capture secret values.

Useful quiescence inventory:

```sql
SELECT usename, application_name, state, count(*)
FROM pg_stat_activity
WHERE datname = current_database()
GROUP BY usename, application_name, state
ORDER BY usename, application_name, state;

SELECT status, count(*)
FROM evm_sweep_sessions
GROUP BY status
ORDER BY status;

SELECT runtime.namespace, state.sweep_enabled, count(*)
FROM chain_asset_states AS state
JOIN chain_runtime_identities AS runtime
  ON runtime.blockchain_id = state.blockchain_id
WHERE runtime.namespace = 'eip155'
GROUP BY runtime.namespace, state.sweep_enabled;
```

## 2. Quiesce Fiatless

1. Stop the API, AdminForth, migration jobs, schedulers, sweep planners, and any
   process using the legacy owner credential. Block new connections at the
   workload/network layer while retaining operator access.
2. Disable EVM sweep capability through the reviewed application/operator path.
   Verify that every `eip155` row reports `sweep_enabled = false`.
3. Let in-flight sweep planning finish or transition through an application-
   supported failure path. Require zero sessions considered nonterminal by the
   deployed workflow. Do not delete or hand-edit sweep evidence to make the
   check pass. Migration 24 locks capability and session state and rejects
   either an enabled EIP-155 asset or any nonterminal sweep session.
4. Re-run the active-session query and terminate remaining application sessions
   using the cluster operator. Abort if an unknown writer reconnects.

Keep EVM sweeping disabled for the whole cutover and rollback window.

## 3. Provision roles and transfer ownership

As a separately authenticated cluster operator, create or alter the four roles
to the exact attributes above. Supply passwords through the approved secret
injection mechanism, not command-line literals. Re-run the membership inventory
and require no memberships involving any of the four roles.

Transfer ownership while workloads remain stopped:

1. `ALTER DATABASE <fiatless_database> OWNER TO fiatless_schema_owner`.
2. Connect to that database and `ALTER SCHEMA public OWNER TO
   fiatless_schema_owner`.
3. Generate explicit `ALTER ... OWNER TO fiatless_schema_owner` statements for
   all public tables, partitioned tables, sequences, views, materialized views,
   foreign tables, routines, domains, enums, and standalone composite types.
4. Save the generated statements as change evidence. A second reviewer must
   compare them with the inventory and confirm that they target only Fiatless
   objects before execution.
5. Re-run the ownership inventory. The database, `public` schema, and every
   public relation, routine, and type must now be owned by
   `fiatless_schema_owner`.

Prefer this explicit transfer on a shared cluster. A reviewed per-database
`REASSIGN OWNED BY <legacy_role> TO fiatless_schema_owner` is acceptable only
when the inventory proves the legacy role owns Fiatless objects exclusively and
the operator understands its shared-object effects. Never use `DROP OWNED` as a
cutover shortcut.

## 4. Apply the boundary migration

On a pre-v1 database this is migration 24. On the v1 baseline the boundary ships in
version 8, so there is nothing to apply here — go straight to the verification
below, which is what actually proves the boundary holds.

Run the normal migration tool once, connected directly as
`fiatless_schema_owner`, with `ON_ERROR_STOP`/equivalent enabled. Production
connections must authenticate the server with TLS (`sslmode=verify-full`, the
approved CA, and the expected hostname); `sslmode=disable` is only for the
local/demo stack.

Do not expose the schema-owner DSN to the API or AdminForth deployment. Remove
it from the migration job environment and rotate or re-seal the credential as
soon as the job completes.

Migration 24 is transactional and fails closed. It verifies role attributes,
memberships, ownership, absence of public `SECURITY DEFINER` routines, and the
disabled EVM sweep gate before changing ACLs. Do not weaken a precondition to
force the migration through; correct the inventory or ownership and retry the
whole migration.

## 5. Verify the boundary

Retain redacted query output in the change record. Verify:

- migration version 24 is applied and the database and `public` schema owner is
  `fiatless_schema_owner`;
- the four role attributes are exact, `fiatless_sweep_writer` is `NOLOGIN`, and
  no prohibited memberships exist;
- no legacy or unapproved role retains database, schema, relation, sequence,
  routine, or default ACLs that can bypass the fixed identities;
- `PUBLIC` cannot connect, create temporary objects, create/use the public
  schema, or execute public routines;
- runtime and admin can connect and use `public`, but cannot create database or
  schema objects;
- `fiatless_runtime` can run API read/write smoke tests, and holds on the
  `evm_sweep_*` planning/evidence tables exactly the privileges the migration
  grants it — mostly `SELECT`, but not only `SELECT`, so read the GRANT
  statements rather than assuming a read-only identity;
- `fiatless_admin` can CRUD `admin_users` and read its reviewed Back Office
  tables, but cannot mutate application or sweep tables;
- future owner-created tables, sequences, functions, types, and schemas are not
  automatically available to runtime, admin, writer, or `PUBLIC`;
- direct connections as `fiatless_sweep_writer` fail.

Perform negative tests inside transactions and roll them back. A permission
denial is expected evidence, not a reason to grant a broader table privilege.
Use `\l+`, `\dn+`, `\dp`, `\df+`, and `\ddp` again to compare the post-state
with the boundary's explicit allowlists.

Deploy the API with only `fiatless_runtime` and AdminForth with only
`fiatless_admin`. Run health checks plus one reversible API and Back Office
smoke flow. Keep the migration workload scaled to zero outside migrations.

## 6. Retire the legacy credential

After successful smoke tests, terminate every remaining session for the legacy
role and revoke its database, schema, table, sequence, and routine privileges.
If it is a dedicated former Fiatless login, set it `NOLOGIN`, clear/expire its
password, remove its secret, and alert on any attempted use. If it is a shared
cluster-bootstrap/operator role, do not disable it blindly; instead rotate it,
remove it from all Fiatless workloads, and restrict it through the platform's
network and secret policies.

Confirm no application manifest, pod/task definition, CI variable, supervisor
environment, or secret policy still exposes the old or schema-owner credential.

## Future sweep writer activation

Do not give `fiatless_sweep_writer` to the API, AdminForth, or a human login. It
remains `NOLOGIN` until a separately reviewed dedicated sweep worker exists.
That deployment may introduce a new, uniquely credentialed `NOINHERIT` login,
grant that login only database `CONNECT` plus membership in
`fiatless_sweep_writer`, and require the worker to use `SET ROLE
fiatless_sweep_writer` for its database transactions.

On PostgreSQL 18, grant the membership explicitly with `INHERIT FALSE`, `SET
TRUE`, and `ADMIN FALSE`. The worker must execute and verify `SET ROLE
fiatless_sweep_writer` on every checked-out pooled connection or transaction;
role state must never be assumed to carry across pool checkout.

Migration 24 up deliberately rejects memberships involving its four fixed
roles. Therefore the future writer grant must be coordinated with a later
reviewed migration/release; revoke the worker membership before replaying the
up migration unless that later migration explicitly changes the gate. The
security-sticky down migration remains able to revoke the capability while a
writer member or active session exists.

## Rollback and failure handling

- If the boundary migration fails, its ACL changes roll back with the transaction. Keep
  workloads stopped, EVM sweeping disabled, and fix the failed precondition.
- Migration 24 down is security-sticky: it removes the dormant writer grants
  and lock-ticket guards but does **not** restore broad `PUBLIC`, runtime,
  admin, or legacy-owner privileges; transfer ownership; drop roles; or restore
  old credentials.
- If the new application deployment fails after migration, keep the new role
  boundary and roll back only to an application version proven to work with
  the least-privilege roles. Prefer a reviewed forward ACL correction over
  restoring a shared-owner credential.
- Restore the pre-cutover backup only under incident authority, into an
  isolated database first, with reconciliation for every write after the
  backup. A restore does not authorize re-enabling EVM sweeping.
- Any ownership reversal, role drop, or reintroduction of a shared owner is a
  separate reviewed change. Never improvise it during the cutover.
