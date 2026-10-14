# Backup, PITR and restore runbook

This runbook defines the backup and restore **contract**: what must be true of
whatever backup system an operator selects, what evidence a restore must
produce, and how that evidence is checked. It also covers the interim logical
backups the repository ships: `scripts/backup/backup-set.sh` writes a backup
set, and `scripts/backup/verify-backup-set.sh` restores one and checks it.

No backup service has been selected or deployed for Fiatless, so this runbook
names none. Encrypted backups, WAL archiving, a DR topology and a **measured
restore drill against a stated RPO/RTO** are human-owned mainnet release gates in
`docs/V1-DEFINITION-OF-DONE.md`. Nothing in this repository asserts that any of
them exist. What this repository owns is the part that can be checked: the
evidence query, its local fixture, the two backup scripts, and the shape of the
contract below.

## Why a restore needs evidence at all

A restore that "completed" is not a restore that is correct. The failures that
matter are silent:

- a snapshot taken mid-write brings back the right *number* of rows with the
  wrong contents;
- a partially replayed WAL restores a database that is internally consistent
  and behind;
- a logical dump restores a subset of tables and reports success;
- a restore lands on a database whose schema version is behind the images that
  will be started against it.

None of those is visible in exit codes or byte counts. Every one of them is
visible in a content digest taken before and after.

## The contract

An operator's backup system satisfies this contract when all of the following
hold. The repository cannot verify them — they are properties of a platform —
so they are stated as acceptance criteria for the human-owned mainnet release gate.

| # | Requirement |
| --- | --- |
| B1 | Backups are encrypted at rest, with keys held outside the database's blast radius |
| B2 | Continuous WAL archiving is enabled; the archive is on separate failure-domain storage from the primary |
| B3 | Point-in-time recovery is possible to any second within the retention window |
| B4 | Retention covers at least one full reconciliation cycle plus the time to notice a defect |
| B5 | Restore is possible into a *new* instance without touching the primary |
| B6 | Backup completion and archive lag are monitored, and lag alerts page |
| B7 | Restore evidence (below) is captured on a schedule, not only during incidents |
| B8 | The restore procedure is executable by someone who did not write it |

### RPO and RTO

These are the targets the platform must be provisioned to meet, and the numbers
the restore drill measures against. They are stated here so the drill has a
pass/fail line rather than a vibe.

| Class | RPO | RTO | Rationale |
| --- | --- | --- | --- |
| Money state (`project_asset_postings`, `withdrawals`, `chain_effects`, reservations) | **0 committed transactions** | 1 hour | A lost posting is a lost balance. Continuous WAL archiving, not periodic snapshots, is what makes this reachable |
| Full database | ≤ 5 minutes | 4 hours | Chain-derived state can be re-ingested; the ledger cannot be recomputed from it |
| Operator/admin state | ≤ 5 minutes | 4 hours | Audit evidence must survive with the money state it explains |

An RPO of zero committed transactions is a statement about the archive, not
about optimism: it is only achievable if WAL archiving is continuous and its
lag is alerted on. If the platform cannot meet it, the honest response is to
change the number here, not to assume it.

### Where Fiatless stands today

**The RPO is the interval between backup sets, and neither target above is
met.** No Fiatless deployment archives WAL, and none takes backups on a
schedule: the nile2 testnet stack has been dumped only before deploys, and
across the 15 dumps the restore drill examined on 2026-10-13 the gaps ran from
17 minutes to about 4.5 days. A logical dump on any schedule loses every
transaction since the last one, so it can never reach "0 committed
transactions".

**Before the pilot, production needs continuous WAL archiving (B2, B3) or a
managed database with point-in-time recovery.** That is a hosting decision;
`application/deploy/production/compose.yml` runs no database on purpose.

**Until then, take backup sets on this interim schedule**, which makes the RPO
one hour:

| When | What |
| --- | --- |
| Every hour, and before every deploy | `scripts/backup/backup-set.sh`, into a new directory per run |
| Every day, and after every deploy | `scripts/backup/verify-backup-set.sh` on the newest set |
| Retention | Keep hourly sets for 48 hours and one set a day for 30 days, unless B4 asks for longer |
| Off the host | Copy each set to storage outside the database host's failure domain, encrypted (B1) |

For example, as a crontab line on the host that runs the local compose stack
(the user must be able to run `docker`; `%` is escaped for cron;
`DEPLOYED_COMMIT` is written at each deploy, see [the commit](#the-commit)).
For a database the operator supplies, replace `--container` with the libpq
variables and `--image` shown in [Taking a backup set](#taking-a-backup-set):

```sh
15 * * * * cd /srv/fiatless && nice -n 10 scripts/backup/backup-set.sh --container local-db-1 --commit "$(cat /srv/fiatless/DEPLOYED_COMMIT)" "/srv/fiatless-backups/$(date -u +\%Y\%m\%dT\%H\%M\%SZ)" >>/var/log/fiatless-backup.log 2>&1
```

A failed run exits non-zero and removes its partial directory, so alert on the
exit status or on the age of the newest set, not on the log.

**The RTO measured so far** (restore drill, 2026-10-13): a 133 MB archive
restored and served reads 64 s after its database container started; the
verify script did the same for nile2's 156 MB set in 52 to 74 s, on a host
shared with other work. Add the time to pull or build the api image. Scanner
catch-up after a real outage was not measured and would dominate.

## Restore evidence

`application/deploy/restore/restore-contract.sql` reduces a database to a small
order-independent evidence set: the applied schema version, the full relation
inventory, and a row count plus content digest for every money-state table.

Capture it **before** the backup and **after** the restore, with identical
session settings, and diff the two:

```sh
EVIDENCE_OPTS='-c DateStyle=ISO,YMD -c TimeZone=UTC -c bytea_output=hex'

# Before: against the source database.
PGOPTIONS="$EVIDENCE_OPTS" psql -X -A -t -q -v ON_ERROR_STOP=1 \
  -f application/deploy/restore/restore-contract.sql "$SOURCE_DSN" > before.txt

# After: against the restored instance.
PGOPTIONS="$EVIDENCE_OPTS" psql -X -A -t -q -v ON_ERROR_STOP=1 \
  -f application/deploy/restore/restore-contract.sql "$RESTORED_DSN" > after.txt

diff before.txt after.txt
```

The session settings are not decoration. A row's `::text` rendering depends on
`DateStyle`, `TimeZone` and `bytea_output`, so two captures taken with
different settings differ for reasons that have nothing to do with the restore.

On a live database the capture and the backup must also share **one
snapshot**. The scanners commit every few seconds, so a capture taken a moment
before the backup differs from it, and the diff fails a perfect restore. A
logical dump can share the capture's exported snapshot, which is what
[`backup-set.sh`](#taking-a-backup-set) does. A physical backup cannot: stop
the writers for the capture, or read the result as the point-in-time case
below.

### Reading the result

| Result | Meaning |
| --- | --- |
| `diff` is empty | Every money-state table restored byte-identical. This is the only passing result |
| A `table ... rows=` count moved | The restore lost or gained committed rows. Identify which, from the line |
| A `digest=` changed with an unchanged count | Content was altered without a count change — a mid-write snapshot or a partial WAL replay. This is the failure a row count cannot see |
| `relations` changed | The restore is structurally incomplete, or the schema moved between the two captures |
| `schema_version` is behind | The restored database is older than the images that will run against it. Apply the migration job before starting the applications |
| The query errors with `relation ... does not exist` | A partial restore. This is deliberate: the query fails loudly rather than quietly returning one line fewer |
| Many `rows=` counts moved, all on tables the application writes continuously | The capture and the backup came from different moments. A drill mistake, not a restore gap: take both from one snapshot |
| Many `digest=` lines changed with unchanged counts, after a restore into a different image | The digests order rows by `t::text` in the database collation, and another libc or collation provider orders them differently. Restore into the source's exact image with `pg_restore -C` |

The evidence covers the schema version, the relation inventory and table
contents. It does not cover owners, grants, functions or triggers: a restore
run with `--no-owner --no-acl` diffs clean and still leaves the runtime role
without its grants. That is why the verify script also compares the schema
(below), and why empty `pg_restore` output is part of a pass.

For point-in-time recovery to a chosen timestamp the two captures will not
match, and should not: you asked for an earlier state. Capture evidence at the
recovery target anyway and keep it — it is the record of exactly what state the
system was returned to, and it is what a later reconciliation is measured
against.

## Taking a backup set

A backup set is one directory holding everything a restore needs and
everything its check needs:

| File | What it is |
| --- | --- |
| `backup.dump` | `pg_dump -Fc --statistics`: the archive, with planner statistics |
| `roles.sql` | `pg_dumpall --roles-only`: the roles every owner and grant in the dump refers to. It carries **password hashes**: never print it, never paste it; count roles with `grep -c '^CREATE ROLE ' roles.sql` |
| `before.txt` | `restore-contract.sql`, captured inside the snapshot the dump was taken from |
| `metadata.txt` | The sha256 of each file, the postgres image's digest, the app commit, the schema version and dirty flag, and the snapshot's UTC time |

The directory is mode 700 and every file in it mode 600. The dump also holds
password hashes and TOTP secrets of console users: copy a set only to
encrypted storage (B1).

On the local compose stack (`application/deploy/local/compose.yml`):

```sh
scripts/backup/backup-set.sh --container nile2-db-1 --commit <the deployed commit> \
  /srv/fiatless-backups/$(date -u +%Y%m%dT%H%M%SZ)
```

The database container is `<compose project>-db-1`. It publishes 5432 on
127.0.0.1 only; the script still runs every client command inside it through
`docker exec`, so the host needs neither a PostgreSQL 18 client nor the
database's credentials. It backs up the container's `POSTGRES_DB`, which the
compose stack sets; name the database with `--database <name>` for a container
without one, such as an instance restored by hand.

**Production runs PostgreSQL 18.** A set is taken with `pg_dump --statistics`,
which exists from version 18 on, by the server's own major version: against a
PostgreSQL 17 server the script stops at `pg_dump: unrecognized option:
statistics` and names the requirement. The migrations apply on 17 too, so
nothing else would warn you.

For production (`application/deploy/production/compose.yml` runs no database:
the operator supplies it), name the database with the libpq environment and
give a postgres image of the server's major version, built on the server's C
library: a Debian image such as `postgres:18.6` for a server on glibc, an
Alpine one only for a server on musl like the local stack's. The client tools
run in a throwaway container of that image on the host network, and the verify
restores into the same image: `before.txt` orders rows in the server's
collation, so a restore into another C library fails the `contract` check.

```sh
PGHOST=db.internal PGPORT=5432 PGUSER=<role> PGDATABASE=fiatless \
PGSSLMODE=verify-full PGSSLROOTCERT=/etc/fiatless/db-ca.pem PGPASSFILE=/etc/fiatless/backup.pgpass \
  scripts/backup/backup-set.sh --image postgres:18.6 --commit <the release commit> \
  /srv/fiatless-backups/$(date -u +%Y%m%dT%H%M%SZ)
```

The role must read every table (the schema owner can). Every step connects to
`PGDATABASE`, `roles.sql`'s `pg_dumpall` included, so one password file line
for that database serves them all. `roles.sql` with password hashes needs a
superuser: a role that cannot read `pg_authid`, as on most managed databases,
stops there with PostgreSQL's `permission denied for table pg_authid`, after
which the script names `--no-role-passwords`. With it the roles restore
without passwords, and each login role's password is set from the secret store
after a restore.

What the script does, in order: it opens a read-only `REPEATABLE READ`
transaction, exports its snapshot, captures `before.txt` in it, runs
`pg_dump --snapshot` on that snapshot, and only then commits; `roles.sql` and
`metadata.txt` come last. A failed run removes its partial directory and exits
non-zero with the cause.

### The commit

`--commit` names the commit the running api was built from. The verify script
builds the api from it, so the backup refuses a commit whose migrations do not
end at the database's schema version. Record the commit at every deploy, for
example `git rev-parse HEAD > /srv/fiatless/DEPLOYED_COMMIT` in the checkout
the images were built from, or the release record of a production image.

## Verifying a backup set

```sh
scripts/backup/verify-backup-set.sh /srv/fiatless-backups/<stamp>
```

It restores the set into throwaway containers and checks it. Everything it
starts carries the label `fiatless.backup-verify=<run>`, publishes no port and
has no network (the api shares the database's loopback), and is removed when it
ends, also after a failure part-way or an interrupt. Run it from a checkout
that holds the set's commit, with `docker`, `git` and `python3`; building the
api and pulling the postgres image by digest need network access the first
time.

It prints one PASS or FAIL line per check and exits 1 on any FAIL:

| Check | Passes when |
| --- | --- |
| `set-files`, `set-digests` | All four files exist, and each matches its sha256 in `metadata.txt`. A truncated, edited or swapped file fails here |
| `set-schema` | `metadata.txt` and `before.txt` name one schema version, and it was not dirty |
| `set-commit` | The app commit is in the checkout and ships migrations up to that version |
| `set-contract` | The checkout's `restore-contract.sql` is the one `before.txt` was captured with |
| `api-image` | The `api-runtime` image builds from the app commit |
| `database` | The set's exact postgres image, by digest, starts with no network |
| `archive` | `backup.dump` is a readable archive of the set's database |
| `roles` | `roles.sql` applies, and holds `fiatless_runtime` |
| `restore` | `pg_restore -C` exits 0 and prints nothing |
| `contract` | `restore-contract.sql` on the restore equals `before.txt` |
| `schema` | `pg_dump -s` of the restore equals the archive's schema, object by object, up to the two deparse forms below; the archive's `NOT VALID` constraints are still the only unvalidated ones |
| `analyze` | After `ANALYZE`, every table that holds rows has planner statistics |
| `readyz` | The api, started with no chain, no mnemonic and no node, and one freshly minted `ledger:read` key, answers as described below |
| `balances` | For every ledger account, `GET /api/v1/balances` equals the posting net and the active holds |
| `quiet` | While the api ran, no table but `task_health` changed (on a database that never booted, the api also seeds its catalog) |
| `cleanup` | Nothing labelled with this run is left |

The set is good only when every line is PASS and the last line reads "All
... checks passed". The five `set-*` checks run first: if one fails, nothing is
started, because restoring a set that is not whole proves nothing.

**The readiness answer of a chainless restore.** The api runs no chain here, so
nothing watches the networks the database has scanned. Two answers pass:

- HTTP 503 `degraded` in which every check but `chains` is ok, `database` and
  `schema` among them, and `chains` failed naming every network of an active
  chain family the set has scanner checkpoints for (by `<name> <network>` or by
  its id; a retired family's networks are not named). This is what readiness
  says of a process that runs no chain over a database with checkpoints: a
  restore that lost its secrets must not look healthy.
- HTTP 200 `ready`, from a release that predates that rule.

Any other answer fails, including `starting` that never settles within 120 s.

**Expected schema differences.** A schema that went through a dump and restore
deparses two things differently, and the check accepts exactly these: a
`col IN (...)` check on a `varchar` column (`ANY ((ARRAY[...])::text[])` comes
back as `ANY (ARRAY[(...)::text, ...])`), and a trigger `WHEN` of nested `OR`s,
which comes back flattened. The archive also holds one constraint created
`NOT VALID` on purpose (`ck_bitcoin_sweep_intents_exact_bytes`, migration 8),
which stays unvalidated. On nile2 at migration 102 (2026-10-13) that was 19
array rewrites, 10 flattened lines and 1 `NOT VALID` constraint. With
`--statistics` the archive also lists objects in another order; the check
compares object by object, so order does not matter.

**What a pass does not prove**: that the secrets, nodes and mnemonics a real
recovery needs exist, or how long the scanners take to catch up. See
[a real recovery](#accepting-a-real-recovery).

### A dump without a set

Every nile2 dump taken before `backup-set.sh` existed (the last on 2026-10-13)
is a bare archive: no `before.txt`, no `roles.sql`, no metadata. Nothing
recorded the source's state at its snapshot, so it cannot pass this check.
Keep such dumps as a last resort and take sets from now on. If one must be
restored, follow [Restoring by hand](#restoring-by-hand) with these changes:

- Step 1: mount the dump at `/set/backup.dump` and run the image the source
  ran (`application/deploy/local/compose.yml` names it). Once the instance is
  up, `DB` comes from the archive:
  `DB=$(docker exec "$NAME" pg_restore -l /set/backup.dump | sed -n 's/^;[[:space:]]*dbname: //p')`.
- Step 2: the roles come from `application/deploy/bootstrap-db-roles.sh`
  (local/demo only; the archives refer only to `fiatless_schema_owner`,
  `fiatless_runtime` and `fiatless_admin`), and the empty database it creates
  must go before `pg_restore -C`:

  ```sh
  docker cp application/deploy/bootstrap-db-roles.sh "$NAME:/tmp/bootstrap-db-roles.sh"
  pw() { od -An -N24 -tx1 /dev/urandom | tr -d ' \n'; }
  docker exec -e FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true -e FIATLESS_SCHEMA_OWNER_PASSWORD="$(pw)" \
    -e FIATLESS_RUNTIME_PASSWORD="$(pw)" -e FIATLESS_ADMIN_PASSWORD="$(pw)" -e POSTGRES_DB="$DB" \
    -e PGUSER=restore_admin "$NAME" sh /tmp/bootstrap-db-roles.sh
  docker exec "$NAME" psql -X -q -U restore_admin -d postgres -c "DROP DATABASE \"$DB\""
  ```

- Step 4 has no `before.txt` to diff. The empty `pg_restore` output, the
  schema check, `ANALYZE` and the api still apply.

## Restoring by hand

These steps restore a set into a new, isolated instance: to look at a set the
verify script refused, or to rehearse. Run the blocks in order in one bash
shell at the repository root, after `umask 077`.

For a real recovery, run steps 2 to 4 against the instance that will serve
instead (B5):

- **Local compose stack**: stop the stack and start only `db` and
  `db-role-bootstrap` on a fresh volume. The bootstrap creates the roles with
  the stack's own passwords and an empty `fiatless` database: drop that
  database, `docker cp` the dump into `<project>-db-1`, and run step 2's
  `pg_restore` there as the stack's `POSTGRES_USER`, skipping `roles.sql`.
  Then start the rest of the stack.
- **Production**: a new instance of the managed service or cluster. Run the
  same `psql` and `pg_restore` commands with PostgreSQL 18 clients and its
  superuser's DSN instead of `docker exec`, `roles.sql` first. A managed
  service keeps superuser to itself, so some of `roles.sql` fails there: apply
  it without `-v ON_ERROR_STOP=1`, read each error, check that
  `fiatless_schema_owner`, `fiatless_runtime` and `fiatless_admin` exist, and
  set from the secret store the password of any of them whose `ALTER ROLE`
  failed.

**1. A new instance of the set's exact image.** The superuser gets a name no
source cluster uses, so `roles.sql` applies cleanly:

```sh
SET=/srv/fiatless-backups/<stamp>
meta() { sed -n "s/^$1=//p" "$SET/metadata.txt"; }
DB=$(meta database)
NAME=fiatless-restore-$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')
W=$(mktemp -d)
POSTGRES_PASSWORD=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n') docker run -d --name "$NAME" \
  --network none -e POSTGRES_USER=restore_admin -e POSTGRES_PASSWORD \
  --mount "type=bind,src=$SET/backup.dump,dst=/set/backup.dump,readonly" "$(meta postgres_image_ref)"
# The entrypoint's first server listens on no TCP port, so this cannot pass before initialisation ends.
until docker exec "$NAME" pg_isready -q -h 127.0.0.1 -U restore_admin; do sleep 0.2; done
```

Do not wait on `docker logs`: nothing is logged after the final "ready to
accept connections", so a `docker logs -f | grep` or `awk` that waits for that
line never returns.

**2. Roles, then the database**, which `pg_restore -C` creates with the
archive's encoding, locale, owner and grants:

```sh
docker exec -i "$NAME" psql -X -q -v ON_ERROR_STOP=1 -U restore_admin -d postgres < "$SET/roles.sql"
time docker exec "$NAME" pg_restore -U restore_admin -d postgres -C /set/backup.dump
```

`pg_restore` reads the dump as root inside the container: the file is mode 600
and owned by the host user who took it. Do not add `-u postgres` to
`docker exec`; that user cannot open it. Restore single-threaded (see risk R4).

**3. Planner statistics.** A set's dump carries them; `ANALYZE` refreshes them,
and is required for an older dump, which carries none (93 of 111 tables had
never been analyzed after the drill's restore):

```sh
docker exec "$NAME" psql -X -q -U restore_admin -d "$DB" -c ANALYZE
```

**4. Evidence and schema.** The database name comes from the set, never from a
catalog lookup, which returns one row per database the instance holds:

```sh
docker exec -i -e PGOPTIONS='-c DateStyle=ISO,YMD -c TimeZone=UTC -c bytea_output=hex' "$NAME" \
  psql -X -A -t -q -v ON_ERROR_STOP=1 -U restore_admin -d "$DB" \
  < application/deploy/restore/restore-contract.sql > "$W/after.txt"
diff "$SET/before.txt" "$W/after.txt"
docker exec "$NAME" pg_restore -s -f - /set/backup.dump > "$W/schema-archive.sql"
docker exec "$NAME" pg_dump -s -U restore_admin -d "$DB" > "$W/schema-restored.sql"
python3 -I scripts/backup/verify-checks.py schema "$W/schema-archive.sql" "$W/schema-restored.sql"
```

The diff must be empty and the schema line must report no unexplained
difference. `roles.sql` restored each login role's password hash, so the
deployment's existing secrets still log in; a set taken with
`--no-role-passwords` needs each one set from the secret store.

**5. Start the applications.** For a real recovery, start the stack against the
instance that serves, with its real configuration, and accept the recovery as
below. Against the isolated instance, start only the api, the way the verify
script does: in the instance's network namespace (`--network container:$NAME`,
`DATABASE_HOST=127.0.0.1`), as `fiatless_runtime` with a throwaway password
(`ALTER ROLE fiatless_runtime PASSWORD ...` first), with `MODE=testnet`, `PORT`,
`DATABASE_SSLMODE=disable` (the instance serves no TLS, and the default
`verify-full` fails with a TLS error), the other `DATABASE_*` settings, and
`API_AUTH_KEYS_JSON` holding one freshly
minted `ledger:read` key; no mnemonic, node URL, webhook key, dynamic-EVM
catalog or rates switch. With nothing to sign with and nowhere to send, it
serves reads and moves no money.

**6. Remove the instance and the scratch files** when you are done:
`docker rm -f -v "$NAME"; rm -rf "$W"`.

### Accepting a real recovery

A green `/readyz` is not proof of recovery. A restore without its chain
configuration composes no chain, and still serves balances and transactions
(risk R2). Accept a real recovery only when:

1. the restore evidence diff is empty, and the schema check reports no
   unexplained difference;
2. `GET /api/v1/networks` lists every network that ran before: every network
   of an active chain family the set has scanner checkpoints for;
3. each of those networks' checkpoints advances. Run this twice, a few minutes
   apart; every `last_successful_scan_at` must move:

   ```sql
   SELECT b.name, b.network, c.stream, c.last_successful_scan_at, c.halted_at
     FROM chain_sync_checkpoints c
     JOIN blockchains b ON b.id = c.blockchain_id
     JOIN chains f ON f.id = b.chain_id
    WHERE f.is_active
    ORDER BY 1, 2, 3;
   ```

4. `/readyz` answers `ready`.

Measure the RTO to the last of these, not to the first `/readyz`.

## Known risks

**R1 — a chainless process over a scanned database.** A restore that lost its
secrets runs no chain. Readiness must not call that healthy: the verify script
accepts it only as `degraded` naming the networks, or as `ready` from a release
that predates that rule.

**R2 — no chain, no networks.** `GET /api/v1/networks` and `/api/v1/assets`
answer an empty list when no chain composes, while balances and transactions
still serve from the restored rows. A client that discovers networks through
`/networks` sees none after such a restore. This is why a real recovery must
list every network that ran before and see its checkpoints advance.

**R3 — heartbeat timeouts under I/O pressure.** On a loaded host the drill's
restored api logged 110 slow `task_health` commits (over 200 ms) and 7
heartbeat timeouts. Readiness stayed ready then, but a lane whose heartbeat
misses its budget fails the `tasks` check, and nile2 itself answered 503 for
about ten minutes on 2026-10-13 while parallel builds saturated its disk. A
backup or a restore on the database's host is that kind of pressure, and
`nice` lowers only CPU priority: run verifies and rehearsals on another disk,
read a transient `tasks` failure during a backup as load before reading it as
a dead lane, and if the verify's `readyz` fails that way, run it again on a
quieter host.

**R4 — `pg_restore -j` does not help.** `chain_blocks` holds 99% of the rows,
and one table restores on one worker. On the drill's 133 MB archive
`pg_restore -j 4` took 74 s against 56 s single-threaded. Restore
single-threaded until the row distribution changes.

## Local verification

`application/backend/internal/release/restore_contract_test.go` runs the same
file against a real PostgreSQL instance and proves the query can distinguish a
faithful restore from a lossy one: it detects a deleted row, an edited row
under an unchanged row count, and a missing table.

```sh
cd application/backend && go test -count=1 -p=1 ./internal/release
```

That is a test of the evidence query. It is not a restore drill and must never
be reported as one. The verify script's own checks are proven the same way,
with no docker and no set:

```sh
scripts/backup/verify-backup-set.sh --self-test
```

## What is still a human gate

- Selecting, provisioning and paying for the backup service: WAL archiving or a
  managed database with point-in-time recovery, before the pilot.
- Encryption keys, their custody and their rotation, and where sets are copied.
- Running the interim schedule above on the production host, and alerting on it.
- Running a real restore from a real backup into a real instance, and
  measuring it, scanner catch-up included, against the RPO/RTO table above.
- DR topology and failover.

Until those are done and their evidence retained, Fiatless is
code-complete/funded-soak-ready, not production-approved.
